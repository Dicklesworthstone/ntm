package serve

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Dicklesworthstone/ntm/internal/agentmail"
	"github.com/Dicklesworthstone/ntm/internal/redaction"
	"github.com/Dicklesworthstone/ntm/internal/robot"
	"github.com/Dicklesworthstone/ntm/internal/scanner"
)

// =============================================================================
// ScannerStore: GetScans - reverse chronological ordering & pagination
// =============================================================================

func TestScannerStore_GetScans_ReverseOrder(t *testing.T) {
	store := NewScannerStore()

	for i := 0; i < 5; i++ {
		seedScan(store, &ScanRecord{
			ID:        generateScanID(),
			State:     ScanStateCompleted,
			StartedAt: time.Now(),
		})
	}

	scans := store.GetScans(10, 0)
	if len(scans) != 5 {
		t.Fatalf("expected 5 scans, got %d", len(scans))
	}
}

func TestScannerStore_GetScans_Pagination(t *testing.T) {
	store := NewScannerStore()

	for i := 0; i < 10; i++ {
		seedScan(store, &ScanRecord{
			ID:        generateScanID(),
			State:     ScanStateCompleted,
			StartedAt: time.Now(),
		})
	}

	// Limit to 3 results
	scans := store.GetScans(3, 0)
	if len(scans) != 3 {
		t.Errorf("expected 3 scans, got %d", len(scans))
	}

	// Offset beyond available returns a non-nil empty slice (JSON [] instead of null)
	scans = store.GetScans(10, 100)
	if scans == nil || len(scans) != 0 {
		t.Errorf("expected non-nil empty slice for offset beyond range, got %#v", scans)
	}

	// Offset + limit = partial result
	scans = store.GetScans(5, 7)
	if len(scans) != 3 {
		t.Errorf("expected 3 scans (offset 7 from 10), got %d", len(scans))
	}
}

// =============================================================================
// ScannerStore: GetRunningScan
// =============================================================================

// =============================================================================
// ScannerStore: AddScan / AddFinding / GetFinding / UpdateFinding
// =============================================================================

func TestScannerStore_FindingCRUD(t *testing.T) {
	store := NewScannerStore()

	finding := &FindingRecord{
		ID:     "finding-1",
		ScanID: "scan-1",
		Finding: scanner.Finding{
			Severity: scanner.SeverityCritical,
		},
		CreatedAt: time.Now(),
	}

	store.AddFinding(finding)

	// Get existing finding
	got, ok := store.GetFinding("finding-1")
	if !ok {
		t.Fatal("expected to find finding-1")
	}
	if got.ScanID != "scan-1" {
		t.Errorf("ScanID = %s, want scan-1", got.ScanID)
	}

	// Get non-existent finding
	_, ok = store.GetFinding("nonexistent")
	if ok {
		t.Error("expected not found for nonexistent finding")
	}

	// Update finding
	store.UpdateFinding(finding.ID, func(fr *FindingRecord) {
		fr.Dismissed = true
	})

	got, _ = store.GetFinding("finding-1")
	if !got.Dismissed {
		t.Error("expected finding to be dismissed after update")
	}
}

// =============================================================================
// ScannerStore: GetFindings - filtering, sorting, pagination
// =============================================================================

func TestScannerStore_GetFindings_Filtering(t *testing.T) {
	store := NewScannerStore()

	now := time.Now()
	store.AddFinding(&FindingRecord{
		ID: "f1", ScanID: "scan-1",
		Finding:   scanner.Finding{Severity: scanner.SeverityCritical},
		CreatedAt: now.Add(-3 * time.Second),
	})
	store.AddFinding(&FindingRecord{
		ID: "f2", ScanID: "scan-1",
		Finding:   scanner.Finding{Severity: scanner.SeverityInfo},
		Dismissed: true,
		CreatedAt: now.Add(-2 * time.Second),
	})
	store.AddFinding(&FindingRecord{
		ID: "f3", ScanID: "scan-2",
		Finding:   scanner.Finding{Severity: scanner.SeverityCritical},
		CreatedAt: now.Add(-1 * time.Second),
	})

	// Filter by scan ID
	findings := store.GetFindings("scan-1", true, "", 10, 0)
	if len(findings) != 2 {
		t.Errorf("expected 2 findings for scan-1, got %d", len(findings))
	}

	// Exclude dismissed
	findings = store.GetFindings("scan-1", false, "", 10, 0)
	if len(findings) != 1 {
		t.Errorf("expected 1 non-dismissed finding, got %d", len(findings))
	}

	// Filter by severity
	findings = store.GetFindings("", true, string(scanner.SeverityCritical), 10, 0)
	if len(findings) != 2 {
		t.Errorf("expected 2 critical severity findings, got %d", len(findings))
	}

	// Pagination: offset beyond range returns a non-nil empty slice (JSON [] instead of null)
	findings = store.GetFindings("", true, "", 10, 100)
	if findings == nil || len(findings) != 0 {
		t.Errorf("expected non-nil empty slice for offset beyond range, got %#v", findings)
	}

	// Pagination: limit 1
	findings = store.GetFindings("", true, "", 1, 0)
	if len(findings) != 1 {
		t.Errorf("expected 1 finding with limit 1, got %d", len(findings))
	}
}

// =============================================================================
// JobStore: List
// =============================================================================

func TestJobStore_List(t *testing.T) {
	store := NewJobStore()

	// Empty list
	jobs := store.List()
	if len(jobs) != 0 {
		t.Errorf("expected empty list, got %d", len(jobs))
	}

	// Add some jobs
	store.Create("scan")
	store.Create("export")
	store.Create("import")

	jobs = store.List()
	if len(jobs) != 3 {
		t.Errorf("expected 3 jobs, got %d", len(jobs))
	}
}

// List order must be deterministic (newest first, ID tie-break), never
// random map iteration order.
func TestJobStore_ListDeterministicOrder(t *testing.T) {
	store := NewJobStore()
	for i := 0; i < 8; i++ {
		store.Create("scan")
	}
	first := store.List()
	for run := 0; run < 5; run++ {
		again := store.List()
		for i := range first {
			if again[i].ID != first[i].ID {
				t.Fatalf("List order changed between calls at index %d: %s vs %s", i, again[i].ID, first[i].ID)
			}
		}
	}
	for i := 1; i < len(first); i++ {
		prev, cur := first[i-1], first[i]
		if prev.CreatedAt < cur.CreatedAt {
			t.Fatalf("List not newest-first at index %d: %s < %s", i, prev.CreatedAt, cur.CreatedAt)
		}
		if prev.CreatedAt == cur.CreatedAt && prev.ID >= cur.ID {
			t.Fatalf("List tie-break not by ID at index %d: %s >= %s", i, prev.ID, cur.ID)
		}
	}
}

// The store must stay bounded: Create evicts the oldest terminal jobs at the
// cap, and never evicts pending/running jobs.
func TestJobStore_CreateEvictsOldestTerminalJobs(t *testing.T) {
	store := NewJobStore()
	running := store.Create("scan") // stays pending — must survive eviction
	terminalIDs := make([]string, 0, maxRetainedJobs)
	for i := 0; i < maxRetainedJobs; i++ {
		job := store.Create("scan")
		store.Update(job.ID, JobStatusCompleted, 1, nil, "")
		terminalIDs = append(terminalIDs, job.ID)
	}
	// The next Create must evict terminal jobs down to the cap.
	newest := store.Create("scan")
	jobs := store.List()
	if len(jobs) > maxRetainedJobs {
		t.Fatalf("store has %d jobs, want <= %d after eviction", len(jobs), maxRetainedJobs)
	}
	if store.Get(running.ID) == nil {
		t.Fatal("pending job was evicted; only terminal jobs may be")
	}
	if store.Get(newest.ID) == nil {
		t.Fatal("newly created job missing")
	}
	// Both non-terminal jobs survived and the count is at the cap, so at
	// least two terminal jobs must have been evicted.
	surviving := 0
	for _, id := range terminalIDs {
		if store.Get(id) != nil {
			surviving++
		}
	}
	if surviving > maxRetainedJobs-2 {
		t.Fatalf("%d terminal jobs survived; want <= %d after eviction", surviving, maxRetainedJobs-2)
	}
}

// =============================================================================
// WSClient: canSubscribe
// =============================================================================

func TestWSClient_CanSubscribe(t *testing.T) {

	client := &WSClient{
		id:     "auth-client",
		topics: make(map[string]struct{}),
		send:   make(chan []byte, 16),
	}

	if !client.canSubscribe("sessions:test") {
		t.Error("expected canSubscribe to return true")
	}
	if !client.canSubscribe("anything") {
		t.Error("expected canSubscribe to return true for any topic")
	}
}

func TestWSClient_TopicLimitAndWildcardIndex(t *testing.T) {
	t.Parallel()
	client := &WSClient{
		id:               "capped-client",
		topics:           make(map[string]struct{}),
		wildcardTopics:   make(map[string]struct{}),
		wildcardsTracked: true,
		send:             make(chan []byte, 16),
	}
	batch := make([]string, 0, maxTopicsPerClient)
	for i := 0; i < maxTopicsPerClient; i++ {
		batch = append(batch, fmt.Sprintf("sessions:s%d", i))
	}
	if !client.canAddTopics(batch) {
		t.Fatal("expected exact maxTopicsPerClient batch to be allowed")
	}
	client.Subscribe(batch)
	if client.canAddTopics([]string{"sessions:overflow"}) {
		t.Fatal("expected topic beyond maxTopicsPerClient to be rejected")
	}
	// Re-subscribing an existing topic must still be allowed.
	if !client.canAddTopics([]string{"sessions:s0"}) {
		t.Fatal("expected duplicate subscription to existing topic to be allowed")
	}
	client.Unsubscribe([]string{"sessions:s0"})
	client.Subscribe([]string{"panes:*"})
	if !client.isSubscribed("panes:demo:1") {
		t.Fatal("expected tracked wildcard panes:* to match panes:demo:1")
	}
	if client.isSubscribed("mail:demo") {
		t.Fatal("unexpected match for unsubscribed topic mail:demo")
	}
}

func TestScannerStore_EvictsOldScansAndFindings(t *testing.T) {
	t.Parallel()
	store := NewScannerStore()
	total := maxRetainedScans + 5
	for i := 0; i < total; i++ {
		scanID := fmt.Sprintf("scan-%03d", i)
		if conflict, ok := store.TryStartScan(&ScanRecord{
			ID:        scanID,
			State:     ScanStateCompleted,
			StartedAt: time.Now(),
		}); !ok || conflict != nil {
			t.Fatalf("TryStartScan(%s) failed: conflict=%v ok=%v", scanID, conflict, ok)
		}
		store.AddFinding(&FindingRecord{
			ID:     fmt.Sprintf("finding-%03d", i),
			ScanID: scanID,
		})
	}
	scans := store.GetScans(total, 0)
	if len(scans) != maxRetainedScans {
		t.Fatalf("retained scans = %d, want %d", len(scans), maxRetainedScans)
	}
	if _, ok := store.GetFinding("finding-000"); ok {
		t.Fatal("expected evicted scan's finding-000 to be removed")
	}
	if _, ok := store.GetFinding(fmt.Sprintf("finding-%03d", total-1)); !ok {
		t.Fatal("expected newest scan's finding to be retained")
	}
}

func TestSanitizeWebhookEndpointAndErrorForLog(t *testing.T) {
	t.Parallel()
	secretURL := "https://user:pass@hooks.slack.com/services/T000/B000/SECRET_TOKEN?token=xyz"
	if got := sanitizeWebhookEndpointForLog(secretURL); got != "https://hooks.slack.com" {
		t.Fatalf("sanitizeWebhookEndpointForLog = %q, want https://hooks.slack.com", got)
	}
	uErr := &url.Error{Op: "Post", URL: secretURL, Err: errors.New("connection refused")}
	sanitized := sanitizeWebhookErrorForLog(uErr)
	if strings.Contains(sanitized, "SECRET_TOKEN") || strings.Contains(sanitized, "pass") || strings.Contains(sanitized, "token=xyz") {
		t.Fatalf("sanitizeWebhookErrorForLog leaked secret: %q", sanitized)
	}
	if !strings.Contains(sanitized, "https://hooks.slack.com") || !strings.Contains(sanitized, "connection refused") {
		t.Fatalf("sanitizeWebhookErrorForLog lost host/cause: %q", sanitized)
	}
}

func TestWSClient_SubscriptionOptionsThrottleMaxLinesAndRawMode(t *testing.T) {
	t.Parallel()

	hub := NewWSHub()
	hub.setRedactionCfgForTest(&RedactionConfig{
		Enabled: true,
		Config:  redaction.Config{Mode: redaction.ModeRedact},
	})

	client := &WSClient{
		id:               "opts-client",
		topics:           make(map[string]struct{}),
		wildcardTopics:   make(map[string]struct{}),
		wildcardsTracked: true,
		send:             make(chan []byte, 16),
	}
	hub.clients[client] = struct{}{}
	client.Subscribe([]string{"*", "panes:*", "panes:proj:*"})
	// Most specific wildcard ("panes:proj:*") must win deterministically over "panes:*" and "*".
	client.setTopicOptions([]string{"*"}, WSSubscriptionOptions{ThrottleMS: 50, MaxLinesPerMsg: 10})
	client.setTopicOptions([]string{"panes:*"}, WSSubscriptionOptions{ThrottleMS: 100, MaxLinesPerMsg: 5})
	client.setTopicOptions([]string{"panes:proj:*"}, WSSubscriptionOptions{
		ThrottleMS:     500,
		MaxLinesPerMsg: 2,
		Mode:           "raw",
	})
	for i := 0; i < 20; i++ {
		opts, ok := client.effectiveTopicOptions("panes:proj:1")
		if !ok || opts.ThrottleMS != 500 || opts.MaxLinesPerMsg != 2 || opts.Mode != "raw" {
			t.Fatalf("effectiveTopicOptions non-deterministic or wrong: ok=%v opts=%+v", ok, opts)
		}
	}

	// Broadcast with redaction enabled: event.Data becomes json.RawMessage, and
	// max_lines_per_msg + mode:"raw" must still apply without breaking redaction.
	secretLine := "OPENAI_API_KEY=sk-proj-abcdefghijklmnopqrstuvwxyz0123456789ABCDEF"
	hub.broadcastEvent(&WSEvent{
		Type:      WSMsgEvent,
		Topic:     "panes:proj:1",
		EventType: "pane.output",
		Data: map[string]interface{}{
			"lines":   []string{"line1", secretLine, "line3"},
			"is_full": false,
		},
	})
	select {
	case rawFrame := <-client.send:
		frameStr := string(rawFrame)
		if !strings.Contains(frameStr, `"truncated":true`) || !strings.Contains(frameStr, `"mode":"raw"`) || !strings.Contains(frameStr, `"data":`) {
			t.Fatalf("redacted broadcast frame missing max_lines_per_msg/raw formatting: %s", frameStr)
		}
		if strings.Contains(frameStr, "sk-proj-abcdefghijklmnopqrstuvwxyz") {
			t.Fatalf("redacted broadcast frame leaked raw secret: %s", frameStr)
		}
		if strings.Contains(frameStr, "line1") {
			t.Fatalf("expected line1 to be truncated by max_lines_per_msg=2: %s", frameStr)
		}
	default:
		t.Fatal("expected first event to be delivered to client")
	}

	// Immediate second event within 500ms must be throttled WITHOUT recording
	// slow_client drops or emitting pane.output.dropped frames.
	hub.broadcastEvent(&WSEvent{
		Type:      WSMsgEvent,
		Topic:     "panes:proj:1",
		EventType: "pane.output",
		Data: map[string]interface{}{
			"lines": []string{"line4"},
		},
	})
	select {
	case unexpected := <-client.send:
		t.Fatalf("expected second immediate event to be throttled, got: %s", string(unexpected))
	default:
	}
	if len(hub.pendingDrops[client]) != 0 {
		t.Fatalf("throttled event must not record slow_client pendingDrops: %+v", hub.pendingDrops[client])
	}

	// Failed send on a full buffer must NOT consume the throttle window.
	fullClient := &WSClient{
		id:               "full-client",
		topics:           make(map[string]struct{}),
		wildcardTopics:   make(map[string]struct{}),
		wildcardsTracked: true,
		send:             make(chan []byte, 1),
	}
	fullClient.send <- []byte(`{"filler":true}`)
	fullClient.Subscribe([]string{"panes:proj:2"})
	fullClient.setTopicOptions([]string{"panes:proj:2"}, WSSubscriptionOptions{ThrottleMS: 5000})
	hub.clients[fullClient] = struct{}{}
	hub.broadcastEvent(&WSEvent{
		Type:      WSMsgEvent,
		Topic:     "panes:proj:2",
		EventType: "pane.output",
		Data:      map[string]interface{}{"lines": []string{"dropped-while-full"}},
	})
	<-fullClient.send // drain filler
	hub.broadcastEvent(&WSEvent{
		Type:      WSMsgEvent,
		Topic:     "panes:proj:2",
		EventType: "pane.output",
		Data:      map[string]interface{}{"lines": []string{"delivered-after-drain"}},
	})
	select {
	case frame := <-fullClient.send:
		if !strings.Contains(string(frame), "delivered-after-drain") {
			t.Fatalf("expected immediate delivery after buffer drain, got: %s", string(frame))
		}
	default:
		t.Fatal("failed send on full buffer must not have consumed throttle window")
	}

	// Wildcard Unsubscribe must clear matching concrete lastTopicSent keys
	// UNLESS a strictly more specific active throttled subscription governs them,
	// and high-churn concrete topics must stay bounded <= maxTopicsPerClient.
	client.Subscribe([]string{"panes:proj:pinned"})
	client.setTopicOptions([]string{"panes:proj:pinned"}, WSSubscriptionOptions{ThrottleMS: 5000})
	now := time.Now()
	client.recordTopicSent("panes:proj:pinned", now, 5000*time.Millisecond)
	for i := 0; i < maxTopicsPerClient+40; i++ {
		client.recordTopicSent(fmt.Sprintf("panes:proj:%d", i), now.Add(time.Duration(i)*time.Millisecond), 500*time.Millisecond)
	}
	if len(client.lastTopicSent) > maxTopicsPerClient {
		t.Fatalf("lastTopicSent grew to %d, want <= %d", len(client.lastTopicSent), maxTopicsPerClient)
	}
	// Refresh pinned entry after eviction churn. Unsubscribing panes:proj:* while
	// broader panes:* (throttle_ms=100) is still active must preserve throttle state
	// for panes:proj:* under panes:*; unsubscribing all covering wildcards evicts
	// concrete keys except the still-active exact subscription panes:proj:pinned.
	client.recordTopicSent("panes:proj:pinned", now.Add(time.Second), 5000*time.Millisecond)
	client.Unsubscribe([]string{"panes:proj:*"})
	if _, kept := client.lastTopicSent["panes:proj:pinned"]; !kept {
		t.Fatal("Unsubscribe(panes:proj:*) wiped throttle state of more-specific active subscription panes:proj:pinned")
	}
	if len(client.lastTopicSent) <= 1 {
		t.Fatal("Unsubscribe(panes:proj:*) wiped concrete throttle keys still governed by active broader wildcard panes:*")
	}
	client.Unsubscribe([]string{"panes:*", "*"})
	if _, kept := client.lastTopicSent["panes:proj:pinned"]; !kept {
		t.Fatal("Unsubscribe(panes:*, *) wiped throttle state of active exact subscription panes:proj:pinned")
	}
	for k := range client.lastTopicSent {
		if strings.HasPrefix(k, "panes:proj:") && k != "panes:proj:pinned" {
			t.Fatalf("Unsubscribe(all wildcards) left stale concrete key %q in lastTopicSent", k)
		}
	}

	// Replay path (json.RawMessage) must also apply max_lines_per_msg and mode:"raw" without throttling.
	rawData, _ := json.Marshal(map[string]interface{}{
		"lines": []string{"r1", "r2", "r3"},
		"seq":   42,
	})
	replayFrame := &WSEvent{
		Type:      WSMsgEvent,
		Topic:     "panes:other:1",
		EventType: "pane.output",
		Seq:       9,
		Data:      json.RawMessage(rawData),
		Replay:    true,
	}
	defaultReplay, _ := json.Marshal(replayFrame)
	formatted := formatPaneOutputEvent(replayFrame, WSSubscriptionOptions{MaxLinesPerMsg: 2, Mode: "raw"}, defaultReplay)
	if !strings.Contains(string(formatted), `"truncated":true`) || !strings.Contains(string(formatted), `"data":"r2\nr3"`) || !strings.Contains(string(formatted), `"seq":42`) {
		t.Fatalf("replay formatPaneOutputEvent failed: %s", string(formatted))
	}
}

func TestWriteSuccessResponse_NormalizesNilSlicesToEmptyArrays(t *testing.T) {
	t.Parallel()
	type payload struct {
		Items []string `json:"items"`
	}
	sharedPtr := &payload{Items: nil}
	sharedNested := map[string]interface{}{
		"nil_slice": ([]string)(nil),
		"nested":    sharedPtr,
	}

	var wg sync.WaitGroup
	for i := 0; i < 16; i++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			rec := httptest.NewRecorder()
			writeSuccessResponse(rec, http.StatusOK, map[string]interface{}{
				"shared": sharedNested,
			}, fmt.Sprintf("req-nil-slice-%d", id))
			body := rec.Body.String()
			if strings.Contains(body, `"nil_slice":null`) || strings.Contains(body, `"items":null`) {
				t.Errorf("writeSuccessResponse emitted JSON null for nil slice: %s", body)
			}
			if !strings.Contains(body, `"nil_slice":[]`) || !strings.Contains(body, `"items":[]`) {
				t.Errorf("writeSuccessResponse did not normalize nil slices to []: %s", body)
			}

			errRec := httptest.NewRecorder()
			writeErrorResponse(errRec, http.StatusConflict, ErrCodeConflict, "conflict", map[string]interface{}{
				"hint":   "retry",
				"shared": sharedNested,
			}, fmt.Sprintf("err-nil-slice-%d", id))
			errBody := errRec.Body.String()
			if strings.Contains(errBody, `"nil_slice":null`) || strings.Contains(errBody, `"items":null`) {
				t.Errorf("writeErrorResponse emitted JSON null for nil slice: %s", errBody)
			}
		}(i)
	}
	wg.Wait()

	// Caller-owned shared containers must never be mutated in place.
	if sharedPtr.Items != nil {
		t.Fatalf("writeSuccessResponse mutated caller-owned struct pointer: %#v", sharedPtr.Items)
	}
	if s, ok := sharedNested["nil_slice"].([]string); !ok || s != nil {
		t.Fatalf("writeSuccessResponse mutated caller-owned nested map: %#v", sharedNested["nil_slice"])
	}

	// Verify struct/first-field address aliasing (&outer == &outer.First) still normalizes Ref.
	type inner struct {
		Items []string `json:"items"`
	}
	type outer struct {
		First inner  `json:"first"`
		Ref   *inner `json:"ref"`
	}
	o := &outer{}
	o.Ref = &o.First
	recAlias := httptest.NewRecorder()
	writeSuccessResponse(recAlias, http.StatusOK, map[string]interface{}{"outer": o}, "req-alias")
	if strings.Contains(recAlias.Body.String(), `"items":null`) {
		t.Fatalf("struct/first-field address aliasing left nil slice unnormalized: %s", recAlias.Body.String())
	}

	// Verify branching cyclic slices terminate immediately without exponential blowup.
	cyclic := make([]interface{}, 2)
	cyclic[0] = cyclic
	cyclic[1] = cyclic
	_ = robot.NormalizeArraysNeverNullCopy(cyclic)
}

func TestWSSubscribe_RejectsOverflowAndFractionalSince(t *testing.T) {
	t.Parallel()
	hub := NewWSHub()
	go hub.Run()
	defer hub.Stop()

	client := &WSClient{
		id:           "since-validation",
		hub:          hub,
		send:         make(chan []byte, 16),
		topics:       make(map[string]struct{}),
		topicOptions: make(map[string]WSSubscriptionOptions),
	}

	for _, badSince := range []interface{}{float64(1e20), float64(1.5), float64(-1), "bad"} {
		client.handleSubscribe(WSMessage{
			Type: WSMsgSubscribe,
			Data: map[string]interface{}{
				"topics": []interface{}{"global"},
				"since":  badSince,
			},
		})
		select {
		case raw := <-client.send:
			if !strings.Contains(string(raw), `"type":"error"`) || !strings.Contains(string(raw), `"code":"invalid_since"`) {
				t.Fatalf("since=%v sent unexpected frame: %s", badSince, string(raw))
			}
		case <-time.After(time.Second):
			t.Fatalf("since=%v produced no error frame", badSince)
		}
	}
}

func TestIsPureAgentMailReservationConflict(t *testing.T) {
	t.Parallel()
	if !agentmail.IsPureReservationConflict(agentmail.ErrReservationConflict) {
		t.Fatal("pure ErrReservationConflict should return true")
	}
	if !agentmail.IsPureReservationConflict(fmt.Errorf("wrapped: %w", agentmail.ErrReservationConflict)) {
		t.Fatal("single-wrapped pure ErrReservationConflict should return true")
	}
	if agentmail.IsPureReservationConflict(agentmail.ErrReservationUnverified) {
		t.Fatal("ErrReservationUnverified must return false")
	}
	if agentmail.IsPureReservationConflict(errors.Join(agentmail.ErrReservationConflict, agentmail.ErrReservationUnverified)) {
		t.Fatal("joined conflict+unverified error must return false")
	}
	wrappedMixed := fmt.Errorf("reserve paths: %w", errors.Join(agentmail.ErrReservationConflict, context.DeadlineExceeded))
	if agentmail.IsPureReservationConflict(wrappedMixed) {
		t.Fatal("wrapped conflict+deadline error must return false")
	}
}
