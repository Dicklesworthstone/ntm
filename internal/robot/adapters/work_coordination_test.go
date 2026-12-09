package adapters

import (
	"context"
	"encoding/json"
	"maps"
	"net/http"
	"net/http/httptest"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Dicklesworthstone/ntm/internal/agentmail"
	"github.com/Dicklesworthstone/ntm/internal/bv"
	"github.com/Dicklesworthstone/ntm/internal/config"
	"github.com/Dicklesworthstone/ntm/internal/handoff"
	"github.com/Dicklesworthstone/ntm/internal/tracker"
)

func TestNormalizeWork(t *testing.T) {
	t.Parallel()

	triage := &bv.TriageResponse{
		Triage: bv.TriageData{
			QuickRef: bv.TriageQuickRef{
				ActionableCount: 3,
			},
			Recommendations: []bv.TriageRecommendation{
				{
					ID:          "bd-1",
					Title:       "Fix adapter",
					Type:        "task",
					Priority:    1,
					Labels:      []string{"robot-redesign", "adapters"},
					Score:       8.5,
					Reasons:     []string{"high impact"},
					UnblocksIDs: []string{"bd-2", "bd-3"},
				},
			},
			QuickWins: []bv.TriageRecommendation{
				{ID: "bd-1"},
			},
			BlockersToClear: []bv.BlockerToClear{
				{ID: "bd-blocker", UnblocksCount: 4},
			},
			ProjectHealth: &bv.ProjectHealth{
				GraphMetrics: &bv.GraphMetrics{
					TotalNodes: 17,
					TotalEdges: 23,
					CycleCount: 1,
					MaxDepth:   5,
					Density:    0.2,
				},
			},
		},
	}

	section := NormalizeWork(WorkInputs{
		Summary: &bv.BeadsSummary{
			Available:  true,
			Total:      10,
			Open:       7,
			InProgress: 2,
			Closed:     3,
			Ready:      3,
			Blocked:    2,
			ReadyPreview: []bv.BeadPreview{
				{ID: "bd-1", Title: "Fix adapter", Priority: "P1"},
			},
			InProgressList: []bv.BeadInProgress{
				{ID: "bd-4", Title: "Existing work", Assignee: "BlueLake"},
			},
		},
		Ready: []bv.BeadPreview{
			{ID: "bd-1", Title: "Fix adapter", Priority: "P1"},
		},
		Blocked: []bv.BeadPreview{
			{ID: "bd-9", Title: "Blocked task", Priority: "P2"},
		},
		InProgress: []bv.BeadInProgress{
			{ID: "bd-4", Title: "Existing work", Assignee: "BlueLake"},
		},
		Triage: triage,
	})

	if !section.Available {
		t.Fatal("expected work section to be available")
	}
	if section.Summary == nil || section.Summary.Ready != 3 {
		t.Fatalf("unexpected summary: %+v", section.Summary)
	}
	if len(section.Ready) != 1 || section.Ready[0].Unblocks != 2 {
		t.Fatalf("unexpected ready items: %+v", section.Ready)
	}
	if section.Ready[0].TitleDisclosure == nil || section.Ready[0].TitleDisclosure.DisclosureState != "visible" {
		t.Fatalf("expected visible title disclosure, got %+v", section.Ready[0].TitleDisclosure)
	}
	if len(section.Blocked) != 1 || section.Blocked[0].ID != "bd-9" {
		t.Fatalf("unexpected blocked items: %+v", section.Blocked)
	}
	if len(section.InProgress) != 1 || section.InProgress[0].Assignee != "BlueLake" {
		t.Fatalf("unexpected in-progress items: %+v", section.InProgress)
	}
	if section.Triage == nil || section.Triage.TopRecommendation == nil || section.Triage.TopRecommendation.ID != "bd-1" {
		t.Fatalf("unexpected triage summary: %+v", section.Triage)
	}
	if section.Graph == nil || section.Graph.CycleCount != 1 {
		t.Fatalf("unexpected graph summary: %+v", section.Graph)
	}
}

func TestNormalizeWorkRedactsSensitiveTitles(t *testing.T) {
	t.Parallel()

	secret := "Bearer " + strings.Repeat("token", 10)
	section := NormalizeWork(WorkInputs{
		Ready: []bv.BeadPreview{
			{ID: "bd-secret", Title: "Rotate credential " + secret, Priority: "P1"},
		},
	})

	if !section.Available {
		t.Fatal("expected work section to be available")
	}
	if len(section.Ready) != 1 {
		t.Fatalf("expected 1 ready item, got %d", len(section.Ready))
	}
	item := section.Ready[0]
	if strings.Contains(item.Title, secret) {
		t.Fatalf("expected title to be redacted, got %q", item.Title)
	}
	if !strings.Contains(item.Title, "[REDACTED:") {
		t.Fatalf("expected redaction placeholder in title, got %q", item.Title)
	}
	if item.TitleDisclosure == nil {
		t.Fatal("expected title disclosure metadata")
	}
	if item.TitleDisclosure.DisclosureState != "redacted" {
		t.Fatalf("disclosure_state = %q, want redacted", item.TitleDisclosure.DisclosureState)
	}
	if item.TitleDisclosure.Findings == 0 {
		t.Fatalf("expected findings count > 0, got %+v", item.TitleDisclosure)
	}
	if strings.Contains(item.TitleDisclosure.Preview, secret) {
		t.Fatalf("expected safe preview to be redacted, got %q", item.TitleDisclosure.Preview)
	}
}

func TestNormalizeWorkMarksLongSafeTitlesPreviewOnly(t *testing.T) {
	t.Parallel()

	longTitle := strings.Repeat("harmless coordination text ", 8)
	section := NormalizeWork(WorkInputs{
		Ready: []bv.BeadPreview{
			{ID: "bd-preview", Title: longTitle, Priority: "P2"},
		},
	})

	if len(section.Ready) != 1 {
		t.Fatalf("expected 1 ready item, got %d", len(section.Ready))
	}
	item := section.Ready[0]
	if item.TitleDisclosure == nil {
		t.Fatal("expected title disclosure metadata")
	}
	if item.TitleDisclosure.DisclosureState != "preview_only" {
		t.Fatalf("disclosure_state = %q, want preview_only", item.TitleDisclosure.DisclosureState)
	}
	if item.Title != item.TitleDisclosure.Preview {
		t.Fatalf("expected preview-only title to match preview, got title=%q preview=%q", item.Title, item.TitleDisclosure.Preview)
	}
	if item.Title == strings.TrimSpace(longTitle) {
		t.Fatalf("expected preview-only title to truncate long content, got %q", item.Title)
	}
	if !strings.HasSuffix(item.TitleDisclosure.Preview, "...") {
		t.Fatalf("expected ellipsis in preview, got %q", item.TitleDisclosure.Preview)
	}
}

func TestNormalizeWorkUnavailable(t *testing.T) {
	t.Parallel()

	section := NormalizeWork(WorkInputs{
		Summary: &bv.BeadsSummary{
			Available: false,
			Reason:    "beads unavailable",
		},
	})

	if section.Available {
		t.Fatal("expected unavailable work section")
	}
	if section.Reason != "beads unavailable" {
		t.Fatalf("reason = %q, want beads unavailable", section.Reason)
	}
}

func TestNormalizeCoordination(t *testing.T) {
	t.Parallel()

	now := time.Date(2026, 3, 22, 4, 0, 0, 0, time.UTC)
	secret := strings.Repeat("s", 20)
	expiringSoon := agentmail.FlexTime{Time: now.Add(30 * time.Minute)}
	later := agentmail.FlexTime{Time: now.Add(3 * time.Hour)}

	section := NormalizeCoordination(CoordinationInputs{
		InboxByAgent: map[string][]agentmail.InboxMessage{
			"BlueLake": {
				{
					ID:          1,
					Subject:     "Claim update",
					From:        "GreenStone",
					ThreadID:    stringPtr("bd-j9jo3.3.2"),
					CreatedTS:   agentmail.FlexTime{Time: now.Add(-10 * time.Minute)},
					Importance:  "urgent",
					AckRequired: true,
					BodyMD:      "Need restart token=" + secret + " before merge",
				},
			},
			"RedHill": {
				{
					ID:        2,
					Subject:   "Coordination",
					ThreadID:  stringPtr("bd-j9jo3.3.2"),
					CreatedTS: agentmail.FlexTime{Time: now.Add(-2 * time.Hour)},
				},
			},
		},
		Reservations: []agentmail.FileReservation{
			{
				ID:          1,
				PathPattern: "internal/robot/adapters/*.go",
				AgentName:   "BlueLake",
				Exclusive:   true,
				Reason:      "bd-j9jo3.3.2",
				CreatedTS:   agentmail.FlexTime{Time: now.Add(-20 * time.Minute)},
				ExpiresTS:   expiringSoon,
			},
			{
				ID:          2,
				PathPattern: "internal/robot/adapters/work_coordination.go",
				AgentName:   "GreenStone",
				Exclusive:   true,
				Reason:      "bd-j9jo3.3.5",
				CreatedTS:   agentmail.FlexTime{Time: now.Add(-5 * time.Minute)},
				ExpiresTS:   later,
			},
		},
		ReservationConflicts: []ReservationConflict{
			{
				Pattern: "internal/robot/adapters/*.go <-> internal/robot/adapters/work_coordination.go",
				Holders: []ReservationHolder{
					{AgentName: "BlueLake"},
					{AgentName: "GreenStone"},
				},
			},
		},
		FileConflicts: []tracker.Conflict{
			{
				Path:     "internal/robot/adapters/work_coordination.go",
				Severity: "critical",
				Agents:   []string{"BlueLake", "GreenStone"},
			},
		},
		Handoff: (&handoff.Handoff{
			Session:          "ntm--robot-redesign",
			Status:           "blocked",
			Goal:             "finish adapter",
			Now:              "resolve reservation conflict",
			UpdatedAt:        now,
			Blockers:         []string{"reservation conflict"},
			ActiveBeads:      []string{"bd-j9jo3.3.2"},
			AgentMailThreads: []string{"bd-j9jo3.3.2"},
			Files: handoff.FileChanges{
				Modified: []string{"internal/robot/adapters/work_coordination.go"},
			},
		}),
		Now:                       now,
		ThreadStaleAfter:          time.Hour,
		ReservationExpiringWithin: time.Hour,
		MailBacklogThreshold:      1,
	})

	if !section.Available {
		t.Fatal("expected coordination section to be available")
	}
	if section.MailComplete || section.ReservationsComplete {
		t.Fatal("nonempty input data must not imply that either source was read completely")
	}
	if section.Mail == nil || section.Mail.TotalUnread != 2 || section.Mail.UrgentUnread != 1 || section.Mail.PendingAck != 1 {
		t.Fatalf("unexpected mail summary: %+v", section.Mail)
	}
	blue := section.Mail.ByAgent["BlueLake"]
	if blue.LatestSubject != "Claim update" {
		t.Fatalf("latest subject = %q, want %q", blue.LatestSubject, "Claim update")
	}
	if !strings.Contains(blue.LatestPreview, "[REDACTED:GENERIC_SECRET:") {
		t.Fatalf("latest preview = %q", blue.LatestPreview)
	}
	if blue.LatestSubjectDisclosure == nil || blue.LatestSubjectDisclosure.DisclosureState != "visible" {
		t.Fatalf("expected visible latest subject disclosure, got %+v", blue.LatestSubjectDisclosure)
	}
	if blue.LatestPreviewDisclosure == nil || blue.LatestPreviewDisclosure.DisclosureState != "redacted" || blue.LatestPreviewDisclosure.Findings != 1 {
		t.Fatalf("expected redacted latest preview disclosure, got %+v", blue.LatestPreviewDisclosure)
	}
	if section.Threads == nil || section.Threads.Active != 1 || section.Threads.TopThreads[0] != "bd-j9jo3.3.2" {
		t.Fatalf("unexpected threads summary: %+v", section.Threads)
	}
	if section.Reservations == nil || section.Reservations.Active != 2 || section.Reservations.Expiring != 1 || section.Reservations.Conflicts != 1 {
		t.Fatalf("unexpected reservations summary: %+v", section.Reservations)
	}
	if section.Handoff == nil || section.Handoff.Status != "blocked" {
		t.Fatalf("unexpected handoff summary: %+v", section.Handoff)
	}
	if section.Handoff.GoalDisclosure == nil || section.Handoff.GoalDisclosure.DisclosureState != "visible" {
		t.Fatalf("expected visible goal disclosure, got %+v", section.Handoff.GoalDisclosure)
	}
	if section.Handoff.NowDisclosure == nil || section.Handoff.NowDisclosure.DisclosureState != "visible" {
		t.Fatalf("expected visible now disclosure, got %+v", section.Handoff.NowDisclosure)
	}
	if len(section.Handoff.BlockerDisclosures) != len(section.Handoff.Blockers) {
		t.Fatalf("expected blocker disclosure metadata for each blocker, got %+v", section.Handoff.BlockerDisclosures)
	}
	if len(section.Problems) < 4 {
		t.Fatalf("expected multiple coordination problems, got %+v", section.Problems)
	}
}

func TestNormalizeCoordinationRedactsHandoffFreeText(t *testing.T) {
	t.Parallel()

	now := time.Date(2026, 3, 22, 4, 0, 0, 0, time.UTC)
	goalSecret := "Bearer " + strings.Repeat("token", 10)
	section := NormalizeCoordination(CoordinationInputs{
		Handoff: (&handoff.Handoff{
			Session:   "ntm--robot-redesign",
			Status:    "blocked",
			Goal:      "Rotate bearer token " + goalSecret,
			Now:       "Tell ops password=secretpass123 before restart",
			UpdatedAt: now,
			Blockers: []string{
				"Waiting on postgres://user:pass123@localhost:5432/db",
			},
		}),
		Now: now,
	})

	if section.Handoff == nil {
		t.Fatal("expected handoff summary")
	}
	if strings.Contains(section.Handoff.Goal, goalSecret) {
		t.Fatalf("expected redacted goal, got %q", section.Handoff.Goal)
	}
	if strings.Contains(section.Handoff.Now, "secretpass123") {
		t.Fatalf("expected redacted now text, got %q", section.Handoff.Now)
	}
	if len(section.Handoff.Blockers) != 1 {
		t.Fatalf("expected 1 blocker, got %+v", section.Handoff.Blockers)
	}
	if strings.Contains(section.Handoff.Blockers[0], "pass123") {
		t.Fatalf("expected redacted blocker, got %q", section.Handoff.Blockers[0])
	}
	if section.Handoff.GoalDisclosure == nil || section.Handoff.GoalDisclosure.DisclosureState != "redacted" {
		t.Fatalf("expected redacted goal disclosure, got %+v", section.Handoff.GoalDisclosure)
	}
	if section.Handoff.NowDisclosure == nil || section.Handoff.NowDisclosure.DisclosureState != "redacted" {
		t.Fatalf("expected redacted now disclosure, got %+v", section.Handoff.NowDisclosure)
	}
	if len(section.Handoff.BlockerDisclosures) != 1 || section.Handoff.BlockerDisclosures[0].DisclosureState != "redacted" {
		t.Fatalf("expected redacted blocker disclosure, got %+v", section.Handoff.BlockerDisclosures)
	}
	if strings.Contains(section.Handoff.GoalDisclosure.Preview, goalSecret) {
		t.Fatalf("expected redacted goal preview, got %q", section.Handoff.GoalDisclosure.Preview)
	}
}

// TestMailBacklogThresholdIsPerAgentAndZeroDisables: [alerts]
// mail_backlog_threshold is the unread count of one agent's inbox (that is how
// --robot-inspect-coordination compares it), but the refresh's swarm problem
// compared the total across every inbox, so many quiet inboxes added up to a
// "backlog". And 0 passed validation but silently became 10, where
// agent_stuck_minutes = 0 disables its check.
func TestMailBacklogThresholdIsPerAgentAndZeroDisables(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 3, 22, 4, 0, 0, 0, time.UTC)
	nextID := 0
	unread := func(n int) []agentmail.InboxMessage {
		messages := make([]agentmail.InboxMessage, 0, n)
		for range n {
			nextID++
			messages = append(messages, agentmail.InboxMessage{ID: nextID, Subject: "update", Importance: "normal", CreatedTS: agentmail.FlexTime{Time: now}})
		}
		return messages
	}
	backlog := func(threshold int, inboxes map[string][]agentmail.InboxMessage) *CoordinationProblem {
		section := NormalizeCoordination(CoordinationInputs{InboxByAgent: inboxes, MailComplete: true, Now: now, MailBacklogThreshold: threshold})
		for _, problem := range section.Problems {
			if problem.Kind == "mail_backlog" {
				return &problem
			}
		}
		return nil
	}

	// Twelve unread across four inboxes, none of which holds five.
	inboxes := map[string][]agentmail.InboxMessage{"BlueLake": unread(3), "GreenStone": unread(3), "RedHill": unread(3), "WhiteFox": unread(3)}
	if problem := backlog(5, inboxes); problem != nil {
		t.Errorf("no inbox holds 5 unread, yet the swarm reported a backlog: %+v", problem)
	}
	// An inbox at the threshold is a backlog, naming only that agent.
	inboxes["BlackOak"] = unread(5)
	if problem := backlog(5, inboxes); problem == nil || !slices.Equal(problem.Agents, []string{"BlackOak"}) {
		t.Errorf("backlog with BlackOak at the threshold = %+v, want exactly BlackOak", problem)
	}

	resolve := func(value int) int {
		cfg := config.Default()
		cfg.Alerts.MailBacklogThreshold = value
		return MailBacklogThreshold(cfg)
	}
	if got := resolve(7); got != 7 {
		t.Fatalf("mail_backlog_threshold = 7 resolved to %d", got)
	}
	if got := MailBacklogThreshold(nil); got != config.DefaultAlertsConfig().MailBacklogThreshold {
		t.Fatalf("no config resolved to %d, want the default", got)
	}
	disabled := resolve(0)
	if problem := backlog(disabled, map[string][]agentmail.InboxMessage{"BlueLake": unread(500)}); problem != nil {
		t.Errorf("mail_backlog_threshold = 0 (resolved to %d) must disable the check, yet 500 unread reported %+v", disabled, problem)
	}
	// The adapter config keeps a resolved "disabled" rather than treating it
	// as unset and restoring the default.
	if got := NewWorkCoordinationAdapter(WorkCoordinationAdapterConfig{MailBacklogThreshold: disabled}).config.MailBacklogThreshold; got != disabled {
		t.Fatalf("adapter replaced the disabled threshold with %d", got)
	}
}

// R1-4: the coordination sweep read each inbox's 25 newest messages, so no
// inbox could count more than 25 unread and a mail_backlog_threshold above 25
// never fired, while the swarm-total check it replaced could. Agent Mail's
// fetch_inbox reports no unread total; when the 25 newest fill the page, the
// sweep reads an unread_only page as large as the threshold needs (bd-nfjuk).
// The stand-in server honors fetch_inbox's limit over a 40-message unread
// inbox, as Agent Mail does.
func TestMailBacklogAboveTheDefaultWindowFires(t *testing.T) {
	t.Parallel()
	project := t.TempDir()
	now := time.Now().UTC()
	const unreadInInbox = 40
	var limits []string
	var mu sync.Mutex
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.Method == http.MethodGet {
			_, _ = w.Write([]byte(`{"status":"ok"}`))
			return
		}
		var req struct {
			ID     any    `json:"id"`
			Method string `json:"method"`
			Params struct {
				Name      string         `json:"name"`
				URI       string         `json:"uri"`
				Arguments map[string]any `json:"arguments"`
			} `json:"params"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			http.Error(w, "invalid request", http.StatusBadRequest)
			return
		}
		respond := func(result any) {
			_ = json.NewEncoder(w).Encode(map[string]any{"jsonrpc": "2.0", "id": req.ID, "result": result})
		}
		resource := func(result any) {
			text, _ := json.Marshal(result)
			respond(map[string]any{"contents": []map[string]any{{"text": string(text)}}})
		}
		switch {
		case req.Params.Name == "health_check":
			respond(map[string]any{"status": "ok"})
		case req.Method == "resources/read" && strings.HasPrefix(req.Params.URI, "resource://agents/"):
			resource(map[string]any{"agents": []map[string]any{{"id": 1, "name": "BlueLake", "last_active_ts": now.Format(time.RFC3339)}}})
		case req.Params.Name == "fetch_inbox":
			requested, _ := req.Params.Arguments["limit"].(float64)
			mu.Lock()
			limits = append(limits, strconv.Itoa(int(requested))+map[bool]string{true: " unread_only", false: ""}[req.Params.Arguments["unread_only"] == true])
			mu.Unlock()
			limit := min(int(requested), unreadInInbox)
			messages := make([]map[string]any, 0, limit)
			for i := range limit {
				messages = append(messages, map[string]any{"id": i + 1, "from": "GreenStone", "subject": "status", "importance": "normal", "created_ts": now.Add(-time.Duration(i) * time.Minute).Format(time.RFC3339)})
			}
			respond(map[string]any{"result": messages})
		case req.Method == "resources/read" && strings.HasPrefix(req.Params.URI, "resource://file_reservations/"):
			resource([]any{})
		default:
			_ = json.NewEncoder(w).Encode(map[string]any{"jsonrpc": "2.0", "id": req.ID, "error": map[string]any{"code": -32601, "message": "unexpected request"}})
		}
	}))
	t.Cleanup(server.Close)

	backlog := func(threshold int) (*CoordinationProblem, *CoordinationSection) {
		t.Helper()
		adapter := NewWorkCoordinationAdapter(WorkCoordinationAdapterConfig{
			ProjectDir: project, AgentMailEnabled: true, MailBacklogThreshold: threshold,
			AgentMailClient: agentmail.NewClient(agentmail.WithBaseURL(server.URL+"/"), agentmail.WithProjectKey(project)),
		})
		section := adapter.collectCoordination(context.Background(), now)
		if !section.MailComplete {
			t.Fatalf("threshold %d: the inbox sweep did not complete: %q", threshold, section.Reason)
		}
		for _, problem := range section.Problems {
			if problem.Kind == "mail_backlog" {
				return &problem, section
			}
		}
		return nil, section
	}
	if problem, section := backlog(30); problem == nil || !slices.Equal(problem.Agents, []string{"BlueLake"}) || !section.Mail.ByAgent["BlueLake"].UnreadLowerBound {
		t.Fatalf("BlueLake holds %d unread messages, at or above mail_backlog_threshold = 30, yet the backlog problem is %+v (unread counted %+v)", unreadInInbox, problem, section.Mail.ByAgent["BlueLake"])
	}
	if problem, section := backlog(41); problem != nil || section.Mail.ByAgent["BlueLake"].Unread != unreadInInbox || section.Mail.ByAgent["BlueLake"].UnreadLowerBound {
		t.Fatalf("40 unread messages are below mail_backlog_threshold = 41, yet %+v (unread counted %+v, want exactly 40)", problem, section.Mail.ByAgent["BlueLake"])
	}
	// The default threshold keeps the default window.
	if problem, _ := backlog(10); problem == nil {
		t.Fatal("40 unread messages must be a backlog at the default threshold")
	}
	mu.Lock()
	defer mu.Unlock()
	// S2-F8: the newest max(25, threshold) messages in any state, so pending
	// acknowledgements up to the threshold are seen; then, when those fill
	// the window, the unread window. 40 messages do not fill 41.
	if want := []string{"30", "30 unread_only", "41", "25", "25 unread_only"}; !slices.Equal(limits, want) {
		t.Fatalf("fetch_inbox requests = %q, want each threshold's window (30, 41, default 25) in any state, then its unread window when that is full: %q", limits, want)
	}
}

// S2-F8: the sweep read only the newest 25 messages in any state, so with
// mail_backlog_threshold above 25 a pending acknowledgement ranked 26th to
// the threshold went uncounted. S2-F4: with the backlog check disabled, the
// unread scan (up to 1000 messages per agent on the Python server) ran for a
// count nothing compares; it is skipped, and the count says it is a lower
// bound.
func TestMailSweepWindowFollowsTheThresholdAndSkipsUnreadScanWhenDisabled(t *testing.T) {
	t.Parallel()
	project := t.TempDir()
	now := time.Now().UTC()
	inbox := coordinationInbox(now, 40, 0, 0)
	inbox[34]["ack_required"] = true // 35th newest: read, unacknowledged
	sweep := func(t *testing.T, threshold int) AgentMailStats {
		t.Helper()
		server := coordinationInboxServer(t, inbox, false)
		adapter := NewWorkCoordinationAdapter(WorkCoordinationAdapterConfig{
			ProjectDir: project, AgentMailEnabled: true, MailBacklogThreshold: threshold,
			AgentMailClient: agentmail.NewClient(agentmail.WithBaseURL(server.URL+"/"), agentmail.WithProjectKey(project)),
		})
		section := adapter.collectCoordination(context.Background(), now)
		if section.Mail == nil {
			t.Fatalf("threshold %d: no mail summary: %q", threshold, section.Reason)
		}
		return section.Mail.ByAgent["BlueLake"]
	}
	if stats := sweep(t, 50); stats.Pending != 1 || !slices.Equal(stats.PendingMessageIDs, []string{"35"}) {
		t.Fatalf("threshold 50: stats %+v, want the pending acknowledgement ranked 35th counted", stats)
	}

	// Disabled, on the Python server: one any-state read, no unread scan,
	// and an honest bound.
	var mu sync.Mutex
	var reads []string
	server := coordinationInboxServer(t, coordinationInbox(now, 30, 0, 0), true, func(uri string) {
		mu.Lock()
		defer mu.Unlock()
		reads = append(reads, uri)
	})
	adapter := NewWorkCoordinationAdapter(WorkCoordinationAdapterConfig{
		ProjectDir: project, AgentMailEnabled: true, MailBacklogThreshold: MailBacklogThreshold(&config.Config{Alerts: config.AlertsConfig{MailBacklogThreshold: 0}}),
		AgentMailClient: agentmail.NewClient(agentmail.WithBaseURL(server.URL+"/"), agentmail.WithProjectKey(project)),
	})
	section := adapter.collectCoordination(context.Background(), now)
	if section.Mail == nil || !section.Mail.ByAgent["BlueLake"].UnreadLowerBound || !section.Mail.UnreadLowerBound {
		t.Fatalf("disabled backlog: mail %+v, want the unread count of a full window marked a lower bound", section.Mail)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(reads) != 1 || !strings.Contains(reads[0], "limit=25") {
		t.Fatalf("disabled backlog: inbox resource reads %q, want only the 25-message any-state window (no unread scan)", reads)
	}
}

// coordinationInboxServer serves one registered agent, BlueLake, whose inbox
// (newest first) is inbox. Like the Rust Agent Mail server, fetch_inbox
// applies unread_only and limit; with python set it stands in for the Python
// server instead (mcp_agent_mail app.py): fetch_inbox rejects mark_read, and
// resource://inbox answers the newest messages in any read state, without
// acknowledgements. Its resource://views/ack-required answers with an error:
// coordinationPythonServerWithAckView serves it. observe sees each inbox
// resource URI read.
func coordinationInboxServer(t *testing.T, inbox []map[string]any, python bool, observe ...func(uri string)) *httptest.Server {
	t.Helper()
	return coordinationServer(t, inbox, python, false, observe...)
}

// coordinationPythonServerWithAckView is coordinationInboxServer standing in
// for the Python server with its resource://views/ack-required/{agent}
// (ack_required_view): ack-required messages with no acknowledgement, newest
// first, message fields only. A message's "ack_ts" key marks it
// acknowledged; no inbox row shows it.
func coordinationPythonServerWithAckView(t *testing.T, inbox []map[string]any) *httptest.Server {
	t.Helper()
	return coordinationServer(t, inbox, true, true)
}

func coordinationServer(t *testing.T, inbox []map[string]any, python, ackView bool, observe ...func(uri string)) *httptest.Server {
	t.Helper()
	page := func(limit int, unreadOnly bool) []map[string]any {
		if limit <= 0 {
			limit = 20
		}
		limit = min(limit, 1000)
		out := []map[string]any{}
		for _, msg := range inbox {
			if len(out) == limit {
				break
			}
			if unreadOnly && msg["read_at"] != nil {
				continue
			}
			row := maps.Clone(msg)
			delete(row, "ack_ts")
			out = append(out, row)
		}
		return out
	}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.Method == http.MethodGet {
			_, _ = w.Write([]byte(`{"status":"ok"}`))
			return
		}
		var req struct {
			ID     any    `json:"id"`
			Method string `json:"method"`
			Params struct {
				Name      string         `json:"name"`
				URI       string         `json:"uri"`
				Arguments map[string]any `json:"arguments"`
			} `json:"params"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			http.Error(w, "invalid request", http.StatusBadRequest)
			return
		}
		respond := func(result any) {
			_ = json.NewEncoder(w).Encode(map[string]any{"jsonrpc": "2.0", "id": req.ID, "result": result})
		}
		resource := func(result any) {
			text, _ := json.Marshal(result)
			respond(map[string]any{"contents": []map[string]any{{"text": string(text)}}})
		}
		switch {
		case req.Params.Name == "health_check":
			respond(map[string]any{"status": "ok"})
		case req.Method == "resources/read" && strings.HasPrefix(req.Params.URI, "resource://agents/"):
			resource(map[string]any{"agents": []map[string]any{{"id": 1, "name": "BlueLake", "last_active_ts": time.Now().UTC().Format(time.RFC3339)}}})
		case req.Params.Name == "fetch_inbox" && python:
			respond(map[string]any{"isError": true, "content": []map[string]string{{"type": "text", "text": "mark_read: Unexpected keyword argument"}}})
		case req.Params.Name == "fetch_inbox":
			limit, _ := req.Params.Arguments["limit"].(float64)
			respond(map[string]any{"result": page(int(limit), req.Params.Arguments["unread_only"] == true)})
		case python && req.Method == "resources/read" && strings.HasPrefix(req.Params.URI, "resource://inbox/BlueLake?"):
			for _, see := range observe {
				see(req.Params.URI)
			}
			u := req.Params.URI[strings.Index(req.Params.URI, "?")+1:]
			var limit int
			for _, kv := range strings.Split(u, "&") {
				if v, ok := strings.CutPrefix(kv, "limit="); ok {
					limit, _ = strconv.Atoi(v)
				}
			}
			messages := page(limit, false)
			resource(map[string]any{"agent": "BlueLake", "count": len(messages), "messages": messages})
		case python && ackView && req.Method == "resources/read" && strings.HasPrefix(req.Params.URI, "resource://views/ack-required/BlueLake?"):
			messages := []map[string]any{}
			for _, msg := range inbox {
				if msg["ack_required"] == true && msg["ack_ts"] == nil {
					messages = append(messages, map[string]any{"id": msg["id"], "subject": msg["subject"], "importance": msg["importance"],
						"ack_required": true, "created_ts": msg["created_ts"], "sender_id": 7, "kind": "to"})
				}
			}
			resource(map[string]any{"agent": "BlueLake", "count": len(messages), "messages": messages})
		case req.Method == "resources/read" && strings.HasPrefix(req.Params.URI, "resource://file_reservations/"):
			resource([]any{})
		default:
			_ = json.NewEncoder(w).Encode(map[string]any{"jsonrpc": "2.0", "id": req.ID, "error": map[string]any{"code": -32601, "message": "unexpected request"}})
		}
	}))
	t.Cleanup(server.Close)
	return server
}

// coordinationInbox is read, then unread, then read messages, newest first.
func coordinationInbox(now time.Time, newerRead, unread, olderRead int) []map[string]any {
	var inbox []map[string]any
	for i := range newerRead + unread + olderRead {
		created := now.Add(-time.Duration(i+1) * time.Minute)
		msg := map[string]any{"id": i + 1, "from": "GreenStone", "subject": "status", "importance": "normal",
			"created_ts": created.Format(time.RFC3339), "read_at": nil}
		if i < newerRead || i >= newerRead+unread {
			msg["read_at"] = created.Add(time.Second).Format(time.RFC3339)
		}
		inbox = append(inbox, msg)
	}
	return inbox
}

// bd-nfjuk: the backlog check counted unread mail among the newest
// max(25, threshold) messages, a lower bound reported as the count. Behind
// 40 newer read messages, 15 unread ones went uncounted and the backlog
// never fired. The count now comes from an unread_only read (filtered by the
// client on a server without unread_only), and the evidence says whether it
// is exact.
func TestMailBacklogCountsUnreadBehindOldReadMail(t *testing.T) {
	t.Parallel()
	project := t.TempDir()
	now := time.Now().UTC()
	collect := func(t *testing.T, inbox []map[string]any, python bool, threshold int) (*CoordinationSection, map[string]any) {
		t.Helper()
		server := coordinationInboxServer(t, inbox, python)
		adapter := NewWorkCoordinationAdapter(WorkCoordinationAdapterConfig{
			ProjectDir: project, AgentMailEnabled: true, MailBacklogThreshold: threshold,
			AgentMailClient: agentmail.NewClient(agentmail.WithBaseURL(server.URL+"/"), agentmail.WithProjectKey(project)),
		})
		section := adapter.collectCoordination(context.Background(), now)
		if section.Mail == nil {
			t.Fatalf("no mail summary: %q", section.Reason)
		}
		raw, _ := json.Marshal(section.Mail.ByAgent["BlueLake"])
		var stats map[string]any
		_ = json.Unmarshal(raw, &stats)
		return section, stats
	}
	hasBacklog := func(section *CoordinationSection) bool {
		for _, problem := range section.Problems {
			if problem.Kind == "mail_backlog" {
				return true
			}
		}
		return false
	}

	for _, python := range []bool{false, true} {
		server := map[bool]string{false: "unread_only server", true: "resource-only server"}[python]
		// 15 unread messages behind 40 read ones, with older read mail after.
		section, stats := collect(t, coordinationInbox(now, 40, 15, 45), python, 10)
		if stats["unread"] != float64(15) || stats["unread_lower_bound"] != nil || !hasBacklog(section) || !section.MailComplete {
			t.Errorf("%s: 15 unread behind 40 read: stats %v backlog=%v complete=%v, want exactly 15 and a backlog at threshold 10",
				server, stats, hasBacklog(section), section.MailComplete)
		}
		// More unread than the unread window: a lower bound, still proof.
		section, stats = collect(t, coordinationInbox(now, 40, 30, 0), python, 10)
		if stats["unread"] != float64(25) || stats["unread_lower_bound"] != true || !hasBacklog(section) || !section.MailComplete {
			t.Errorf("%s: 30 unread behind 40 read: stats %v backlog=%v complete=%v, want a lower bound of 25 and a backlog",
				server, stats, hasBacklog(section), section.MailComplete)
		}
		// Old read mail only: exactly none unread.
		section, stats = collect(t, coordinationInbox(now, 60, 0, 0), python, 10)
		if stats["unread"] != float64(0) || stats["unread_lower_bound"] != nil || hasBacklog(section) || !section.MailComplete {
			t.Errorf("%s: 60 read: stats %v backlog=%v complete=%v, want exactly 0", server, stats, hasBacklog(section), section.MailComplete)
		}
	}

	// A resource-only server can be read only 1000 messages deep: unread mail
	// behind 1000 read ones is unknown, and so is the backlog.
	section, stats := collect(t, coordinationInbox(now, 1000, 15, 0), true, 10)
	if stats["unread_lower_bound"] != true || hasBacklog(section) || section.MailComplete ||
		!strings.Contains(section.Reason, "a backlog is not ruled out") {
		t.Fatalf("unread behind the scan cap: stats %v complete=%v reason %q, want a lower bound that leaves the mail sweep incomplete",
			stats, section.MailComplete, section.Reason)
	}
}

// bd-qwihy: the status sweep counted every read ack-required message on the
// Python server as a pending acknowledgement, though its inbox reports no
// acknowledgements and the agent may have acknowledged it. It now takes the
// state from the server's ack-required view; where that cannot be read, the
// message is counted as of unknown acknowledgement, not pending, as
// commit-ready reports it.
func TestMailSweepReadsPythonAckStateOrMarksItUnknown(t *testing.T) {
	t.Parallel()
	project := t.TempDir()
	now := time.Now().UTC()
	inbox := coordinationInbox(now, 4, 1, 0)
	for _, msg := range inbox {
		msg["ack_required"] = true
	}
	inbox[0]["ack_ts"] = now.Format(time.RFC3339) // read, acknowledged
	inbox[1]["ack_ts"] = now.Format(time.RFC3339) // read, acknowledged
	// 3 and 4 are read and unacknowledged; 5 is unread, so unacknowledged.
	sweep := func(t *testing.T, server *httptest.Server) (*MailSummary, AgentMailStats) {
		t.Helper()
		adapter := NewWorkCoordinationAdapter(WorkCoordinationAdapterConfig{
			ProjectDir: project, AgentMailEnabled: true, MailBacklogThreshold: 10,
			AgentMailClient: agentmail.NewClient(agentmail.WithBaseURL(server.URL+"/"), agentmail.WithProjectKey(project)),
		})
		section := adapter.collectCoordination(context.Background(), now)
		if section.Mail == nil {
			t.Fatalf("no mail summary: %q", section.Reason)
		}
		return section.Mail, section.Mail.ByAgent["BlueLake"]
	}

	mail, stats := sweep(t, coordinationPythonServerWithAckView(t, inbox))
	if mail.PendingAck != 3 || stats.Pending != 3 || !slices.Equal(stats.PendingMessageIDs, []string{"3", "4", "5"}) ||
		mail.AckUnknown != 0 || stats.AckUnknown != 0 {
		t.Fatalf("with the ack-required view: mail %+v stats %+v, want 3, 4 and 5 pending and none unknown", mail, stats)
	}

	mail, stats = sweep(t, coordinationInboxServer(t, inbox, true))
	if mail.PendingAck != 1 || !slices.Equal(stats.PendingMessageIDs, []string{"5"}) || mail.AckUnknown != 4 || stats.AckUnknown != 4 {
		t.Fatalf("without the view: mail %+v stats %+v, want only the unread 5 pending and the 4 read ones unknown", mail, stats)
	}
	raw, _ := json.Marshal(stats)
	if !strings.Contains(string(raw), `"ack_unknown":4`) {
		t.Fatalf("stats JSON %s must report the unknown acknowledgements", raw)
	}
}

func TestNormalizeCoordinationMailIgnoresReadMessagesForUnreadCounts(t *testing.T) {
	t.Parallel()

	now := time.Date(2026, 3, 22, 4, 0, 0, 0, time.UTC)
	readAt := &agentmail.FlexTime{Time: now.Add(-time.Minute)}

	section := NormalizeCoordination(CoordinationInputs{
		InboxByAgent: map[string][]agentmail.InboxMessage{
			"BlueLake": {
				{ID: 1, Subject: "acknowledged urgent", Importance: "urgent", AckRequired: true, ReadAt: readAt, AcknowledgedAt: readAt},
				{ID: 2, Subject: "unread urgent", Importance: "urgent", AckRequired: true, CreatedTS: agentmail.FlexTime{Time: now}},
				{ID: 3, Subject: "unread normal", Importance: "normal", CreatedTS: agentmail.FlexTime{Time: now.Add(-time.Minute)}},
			},
		},
		Now:              now,
		ThreadStaleAfter: time.Hour,
	})

	if section.Mail == nil {
		t.Fatal("expected mail summary")
	}
	if section.Mail.TotalUnread != 2 || section.Mail.UrgentUnread != 1 || section.Mail.PendingAck != 1 {
		t.Fatalf("unexpected mail summary: %+v", section.Mail)
	}
	blue := section.Mail.ByAgent["BlueLake"]
	if blue.Unread != 2 || blue.Urgent != 1 || blue.Pending != 1 {
		t.Fatalf("unexpected agent mail stats: %+v", blue)
	}
}

func TestNormalizeCoordinationMailIdentitySetsStableAcrossOrderAndDuplicates(t *testing.T) {
	t.Parallel()

	now := time.Date(2026, 3, 22, 4, 0, 0, 0, time.UTC)
	receipt := &agentmail.FlexTime{Time: now.Add(-time.Minute)}
	inbox := []agentmail.InboxMessage{
		{ID: 30, AckRequired: true, Importance: "urgent"},
		{ID: 10, AckRequired: true, ReadAt: receipt},
		{ID: 20, Importance: "urgent"},
		{ID: 40, AckRequired: true, Importance: "urgent", ReadAt: receipt, AcknowledgedAt: receipt},
		{ID: 50, AckRequired: true, AcknowledgedAt: receipt},
		{ID: 60},
	}
	forward := append(slices.Clone(inbox), inbox[0], inbox[1])
	reversed := slices.Clone(forward)
	slices.Reverse(reversed)

	for _, tc := range []struct {
		name  string
		inbox []agentmail.InboxMessage
	}{
		{name: "forward", inbox: forward},
		{name: "reversed", inbox: reversed},
	} {
		t.Run(tc.name, func(t *testing.T) {
			section := NormalizeCoordination(CoordinationInputs{
				InboxByAgent: map[string][]agentmail.InboxMessage{
					"BlueLake": tc.inbox,
					"RedFox":   {inbox[0], inbox[0]},
					"Empty":    {},
				},
				MailComplete: false,
				Now:          now,
			})
			if section.Mail == nil || section.MailComplete || !section.Available {
				t.Fatalf("partial successful inboxes lost their authority: %+v", section)
			}
			mail := section.Mail
			if mail.TotalUnread != 5 || mail.UrgentUnread != 3 || mail.PendingAck != 3 {
				t.Fatalf("duplicate rows or shared recipient IDs changed counts: %+v", mail)
			}
			blue := mail.ByAgent["BlueLake"]
			if blue.Unread != 4 || blue.Urgent != 2 || blue.Pending != 2 {
				t.Fatalf("unexpected BlueLake counts: %+v", blue)
			}
			if !slices.Equal(blue.PendingMessageIDs, []string{"10", "30"}) ||
				!slices.Equal(blue.UrgentMessageIDs, []string{"20", "30"}) {
				t.Fatalf("recipient category membership is not canonical: %+v", blue)
			}
			red := mail.ByAgent["RedFox"]
			if red.Unread != 1 || red.Urgent != 1 || red.Pending != 1 ||
				!slices.Equal(red.PendingMessageIDs, []string{"30"}) ||
				!slices.Equal(red.UrgentMessageIDs, []string{"30"}) {
				t.Fatalf("broadcast identity was lost or counted twice: %+v", red)
			}
			empty, ok := mail.ByAgent["Empty"]
			if !ok || empty.Unread != 0 || empty.Pending != 0 || empty.Urgent != 0 ||
				len(empty.PendingMessageIDs) != 0 || len(empty.UrgentMessageIDs) != 0 {
				t.Fatalf("successful empty inbox lost its explicit observation: %+v", mail.ByAgent)
			}
			if _, ok := mail.ByAgent["Failed"]; ok {
				t.Fatal("normalization invented an observation for an omitted inbox")
			}
		})
	}
}

func TestNormalizeCoordinationMailIdentityChangesWithoutCountChanges(t *testing.T) {
	t.Parallel()

	now := time.Date(2026, 3, 22, 4, 0, 0, 0, time.UTC)
	readAt := &agentmail.FlexTime{Time: now.Add(-time.Minute)}
	normalize := func(pendingID, urgentID, normalID int) AgentMailStats {
		t.Helper()
		section := NormalizeCoordination(CoordinationInputs{
			InboxByAgent: map[string][]agentmail.InboxMessage{
				"BlueLake": {
					{ID: pendingID, AckRequired: true, ReadAt: readAt},
					{ID: urgentID, Importance: "urgent"},
					{ID: normalID},
				},
			},
			MailComplete: true,
			Now:          now,
		})
		if section.Mail == nil {
			t.Fatal("successful inbox did not produce a mail summary")
		}
		stats := section.Mail.ByAgent["BlueLake"]
		if stats.Unread != 2 || stats.Pending != 1 || stats.Urgent != 1 {
			t.Fatalf("identity-only replacement changed counts: %+v", stats)
		}
		return stats
	}

	original := normalize(101, 201, 301)
	pendingChanged := normalize(102, 201, 301)
	if !slices.Equal(pendingChanged.PendingMessageIDs, []string{"102"}) ||
		slices.Equal(original.PendingMessageIDs, pendingChanged.PendingMessageIDs) ||
		!slices.Equal(original.UrgentMessageIDs, pendingChanged.UrgentMessageIDs) {
		t.Fatalf("pending replacement was lost or changed urgent membership: before=%+v after=%+v", original, pendingChanged)
	}
	urgentChanged := normalize(101, 202, 301)
	if !slices.Equal(urgentChanged.UrgentMessageIDs, []string{"202"}) ||
		slices.Equal(original.UrgentMessageIDs, urgentChanged.UrgentMessageIDs) ||
		!slices.Equal(original.PendingMessageIDs, urgentChanged.PendingMessageIDs) {
		t.Fatalf("urgent replacement was lost or changed pending membership: before=%+v after=%+v", original, urgentChanged)
	}
	normalChanged := normalize(101, 201, 302)
	if !slices.Equal(original.PendingMessageIDs, normalChanged.PendingMessageIDs) ||
		!slices.Equal(original.UrgentMessageIDs, normalChanged.UrgentMessageIDs) {
		t.Fatalf("ordinary mail changed actionable message membership: before=%+v after=%+v", original, normalChanged)
	}
}

func TestNormalizeCoordinationMailIdentityPreservesLargeIDs(t *testing.T) {
	t.Parallel()
	if strconv.IntSize < 64 {
		t.Skip("Agent Mail IDs above 2^53 require a 64-bit int")
	}

	want := []string{"9007199254740992", "9007199254740993"}
	var inbox []agentmail.InboxMessage
	for _, rawID := range want {
		id, err := strconv.Atoi(rawID)
		if err != nil {
			t.Fatal(err)
		}
		inbox = append(inbox, agentmail.InboxMessage{
			ID: id, AckRequired: true, Importance: "urgent",
		})
	}
	section := NormalizeCoordination(CoordinationInputs{
		InboxByAgent: map[string][]agentmail.InboxMessage{"BlueLake": inbox},
		MailComplete: true,
		Now:          time.Date(2026, 3, 22, 4, 0, 0, 0, time.UTC),
	})
	if section.Mail == nil {
		t.Fatal("successful inbox did not produce a mail summary")
	}
	stats := section.Mail.ByAgent["BlueLake"]
	if stats.Pending != 2 || stats.Urgent != 2 ||
		!slices.Equal(stats.PendingMessageIDs, want) ||
		!slices.Equal(stats.UrgentMessageIDs, want) {
		t.Fatalf("distinct large message IDs were rounded or lost: %+v", stats)
	}
}

func TestNormalizeCoordinationMarksLongSafeHandoffPreviewOnly(t *testing.T) {
	t.Parallel()

	now := time.Date(2026, 3, 22, 4, 0, 0, 0, time.UTC)
	longNow := strings.Repeat("normal handoff detail ", 8)
	section := NormalizeCoordination(CoordinationInputs{
		Handoff: (&handoff.Handoff{
			Session:   "ntm--robot-redesign",
			Status:    "in_progress",
			Goal:      "complete queue wiring",
			Now:       longNow,
			UpdatedAt: now,
		}),
		Now: now,
	})

	if section.Handoff == nil {
		t.Fatal("expected handoff summary")
	}
	if section.Handoff.NowDisclosure == nil {
		t.Fatal("expected now disclosure metadata")
	}
	if section.Handoff.NowDisclosure.DisclosureState != "preview_only" {
		t.Fatalf("disclosure_state = %q, want preview_only", section.Handoff.NowDisclosure.DisclosureState)
	}
	if section.Handoff.Now != section.Handoff.NowDisclosure.Preview {
		t.Fatalf("expected preview-only handoff text to match preview, got now=%q preview=%q", section.Handoff.Now, section.Handoff.NowDisclosure.Preview)
	}
	if section.Handoff.Now == strings.TrimSpace(longNow) {
		t.Fatalf("expected preview-only handoff text to truncate long content, got %q", section.Handoff.Now)
	}
	if !strings.HasSuffix(section.Handoff.NowDisclosure.Preview, "...") {
		t.Fatalf("expected ellipsis in preview, got %q", section.Handoff.NowDisclosure.Preview)
	}
}

func TestNormalizeCoordinationDerivesReservationConflicts(t *testing.T) {
	t.Parallel()

	now := time.Date(2026, 3, 22, 4, 0, 0, 0, time.UTC)
	section := NormalizeCoordination(CoordinationInputs{
		Reservations: []agentmail.FileReservation{
			{
				ID:          1,
				PathPattern: "internal/robot/*.go",
				AgentName:   "BlueLake",
				Exclusive:   true,
				CreatedTS:   agentmail.FlexTime{Time: now.Add(-5 * time.Minute)},
				ExpiresTS:   agentmail.FlexTime{Time: now.Add(time.Hour)},
			},
			{
				ID:          2,
				PathPattern: "internal/robot/work_coordination.go",
				AgentName:   "GreenStone",
				Exclusive:   true,
				CreatedTS:   agentmail.FlexTime{Time: now.Add(-3 * time.Minute)},
				ExpiresTS:   agentmail.FlexTime{Time: now.Add(time.Hour)},
			},
		},
		Now: now,
	})

	if section.Reservations == nil {
		t.Fatal("expected reservations summary")
	}
	if section.Reservations.Conflicts != 1 {
		t.Fatalf("conflicts = %d, want 1", section.Reservations.Conflicts)
	}
	found := false
	for _, problem := range section.Problems {
		if problem.Kind == "reservation_conflict" {
			found = true
			break
		}
	}
	if !found {
		t.Fatalf("expected derived reservation conflict problem, got %+v", section.Problems)
	}
}

// Reservation overlap compares the patterns' path languages, as the
// coordinator does. Matching one glob against the other's literal spelling
// missed globs that only intersect, and a plain string glob let * cross
// directories.
func TestNormalizeCoordinationReservationOverlapUsesPathSemantics(t *testing.T) {
	t.Parallel()

	now := time.Date(2026, 3, 22, 4, 0, 0, 0, time.UTC)
	later := agentmail.FlexTime{Time: now.Add(time.Hour)}
	for _, tc := range []struct {
		name              string
		left, right       string
		leftExp, rightExp agentmail.FlexTime
		wantConflicts     int
	}{
		{name: "intersecting globs", left: "src/*/main.go", right: "src/service/*.go", leftExp: later, rightExp: later, wantConflicts: 1},
		{name: "star stays within a directory", left: "src/*.go", right: "src/deep/main.go", leftExp: later, rightExp: later, wantConflicts: 0},
		// bd-m85oy: the same semantics as the guard and the coordinator
		// (agentmail.ReservationsConflict), with the section's project key.
		{name: "absolute spelling inside the project", left: "/work/repo/src/a.go", right: "src/a.go", leftExp: later, rightExp: later, wantConflicts: 1},
		{name: "unqualified glob at any depth", left: "*.go", right: "src/deep/main.go", leftExp: later, rightExp: later, wantConflicts: 1},
		{name: "brace alternation", left: "src/{a,b}.go", right: "src/b.go", leftExp: later, rightExp: later, wantConflicts: 1},
		// S2-F3: a reservation with no expiry is active (FileReservation.ActiveAt).
		{name: "no expiry is active", left: "src/a.go", right: "src/a.go", rightExp: later, wantConflicts: 1},
		{name: "expired is not", left: "src/a.go", right: "src/a.go", leftExp: agentmail.FlexTime{Time: now.Add(-time.Second)}, rightExp: later, wantConflicts: 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			section := NormalizeCoordination(CoordinationInputs{
				ProjectDir: "/work/repo",
				Reservations: []agentmail.FileReservation{
					{ID: 1, PathPattern: tc.left, AgentName: "BlueLake", Exclusive: true, ExpiresTS: tc.leftExp},
					{ID: 2, PathPattern: tc.right, AgentName: "GreenStone", Exclusive: true, ExpiresTS: tc.rightExp},
				},
				Now: now,
			})
			if section.Reservations == nil || section.Reservations.Conflicts != tc.wantConflicts {
				t.Fatalf("%s vs %s: reservations = %+v, want %d conflict(s)", tc.left, tc.right, section.Reservations, tc.wantConflicts)
			}
		})
	}
}

func mustJSONText(t *testing.T, value any) string {
	t.Helper()

	data, err := json.Marshal(value)
	if err != nil {
		t.Fatalf("marshal JSON text: %v", err)
	}
	return string(data)
}

func writeJSONRPCResult(t *testing.T, w http.ResponseWriter, id interface{}, result any) {
	t.Helper()

	data, err := json.Marshal(result)
	if err != nil {
		t.Fatalf("marshal JSON-RPC result: %v", err)
	}
	writeJSONRPCResponse(t, w, agentmail.JSONRPCResponse{
		JSONRPC: "2.0",
		ID:      id,
		Result:  data,
	})
}

func writeJSONRPCError(t *testing.T, w http.ResponseWriter, id interface{}, code int, message string) {
	t.Helper()

	writeJSONRPCResponse(t, w, agentmail.JSONRPCResponse{
		JSONRPC: "2.0",
		ID:      id,
		Error:   &agentmail.JSONRPCError{Code: code, Message: message},
	})
}

func writeJSONRPCResponse(t *testing.T, w http.ResponseWriter, resp agentmail.JSONRPCResponse) {
	t.Helper()

	w.Header().Set("Content-Type", "application/json")
	if err := json.NewEncoder(w).Encode(resp); err != nil {
		t.Fatalf("encode JSON-RPC response: %v", err)
	}
}

func stringPtr(v string) *string {
	return &v
}

func TestComputeSourceHealth(t *testing.T) {
	t.Parallel()

	now := time.Date(2026, 3, 22, 4, 0, 0, 0, time.UTC)
	config := SourceHealthConfig{
		StaleAfter:    30 * time.Second,
		DegradedAfter: 60 * time.Second,
	}

	tests := []struct {
		name          string
		results       []AdapterResult
		wantAllFresh  bool
		wantDegraded  []string
		wantAvailable map[string]bool
	}{
		{
			name: "all_healthy",
			results: []AdapterResult{
				{Name: "work_coordination", Available: true, CollectedAt: now.Add(-5 * time.Second)},
				{Name: "tmux", Available: true, CollectedAt: now.Add(-10 * time.Second)},
			},
			wantAllFresh:  true,
			wantDegraded:  nil,
			wantAvailable: map[string]bool{"work_coordination": true, "tmux": true},
		},
		{
			name: "one_stale",
			results: []AdapterResult{
				{Name: "work_coordination", Available: true, CollectedAt: now.Add(-5 * time.Second)},
				{Name: "tmux", Available: true, CollectedAt: now.Add(-60 * time.Second)},
			},
			wantAllFresh:  false,
			wantDegraded:  []string{"tmux"},
			wantAvailable: map[string]bool{"work_coordination": true, "tmux": true},
		},
		{
			name: "one_unavailable",
			results: []AdapterResult{
				{Name: "work_coordination", Available: true, CollectedAt: now.Add(-5 * time.Second)},
				{Name: "beads", Available: false},
			},
			wantAllFresh:  false,
			wantDegraded:  []string{"beads"},
			wantAvailable: map[string]bool{"work_coordination": true, "beads": false},
		},
		{
			name: "collection_error",
			results: []AdapterResult{
				{Name: "work_coordination", Available: true, CollectedAt: now.Add(-5 * time.Second)},
				{Name: "caut", Available: true, Error: errTest},
			},
			wantAllFresh:  false,
			wantDegraded:  []string{"caut"},
			wantAvailable: map[string]bool{"work_coordination": true, "caut": false},
		},
		{
			name: "awaiting_first_collection",
			results: []AdapterResult{
				{Name: "mail", Available: true}, // No CollectedAt
			},
			wantAllFresh:  false,
			wantDegraded:  []string{"mail"},
			wantAvailable: map[string]bool{"mail": true},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			health := ComputeSourceHealth(tc.results, config, now)

			if health.AllFresh != tc.wantAllFresh {
				t.Errorf("AllFresh = %v, want %v", health.AllFresh, tc.wantAllFresh)
			}

			if len(health.Degraded) != len(tc.wantDegraded) {
				t.Errorf("Degraded = %v, want %v", health.Degraded, tc.wantDegraded)
			}

			for name, wantAvail := range tc.wantAvailable {
				if info, ok := health.Sources[name]; !ok {
					t.Errorf("missing source %q", name)
				} else if info.Available != wantAvail {
					t.Errorf("source %q: Available = %v, want %v", name, info.Available, wantAvail)
				}
			}
		})
	}
}

func TestComputeDegradedFeatures(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name         string
		health       *SourceHealthSection
		wantFeatures int
	}{
		{
			name: "all_fresh_no_degraded",
			health: &SourceHealthSection{
				AllFresh: true,
				Sources:  map[string]SourceInfo{},
				Degraded: nil,
			},
			wantFeatures: 0,
		},
		{
			name: "one_degraded_source",
			health: &SourceHealthSection{
				AllFresh: false,
				Sources: map[string]SourceInfo{
					"work_coordination": {Available: false, Degraded: true},
				},
				Degraded: []string{"work_coordination"},
			},
			wantFeatures: 3, // work_section, coordination_section, bead_triage
		},
		{
			name: "multiple_degraded_sources",
			health: &SourceHealthSection{
				AllFresh: false,
				Sources: map[string]SourceInfo{
					"tmux":  {Available: false, Degraded: true},
					"beads": {Available: false, Degraded: true},
				},
				Degraded: []string{"tmux", "beads"},
			},
			wantFeatures: 6, // session_list, agent_detection, pane_output + work_section, bead_triage, dependency_graph
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			features := ComputeDegradedFeatures(tc.health)
			if len(features) != tc.wantFeatures {
				t.Errorf("got %d features, want %d: %+v", len(features), tc.wantFeatures, features)
			}
		})
	}
}

func TestSourceHealthReasonCodes(t *testing.T) {
	t.Parallel()

	now := time.Date(2026, 3, 22, 4, 0, 0, 0, time.UTC)
	config := DefaultSourceHealthConfig()

	// Test unavailable source gets correct reason code
	health := ComputeSourceHealth([]AdapterResult{
		{Name: "test", Available: false},
	}, config, now)

	if info, ok := health.Sources["test"]; !ok {
		t.Fatal("missing test source")
	} else if info.ReasonCode != ReasonHealthSourceUnavailable {
		t.Errorf("ReasonCode = %q, want %q", info.ReasonCode, ReasonHealthSourceUnavailable)
	}

	// Test stale source gets correct reason code
	health = ComputeSourceHealth([]AdapterResult{
		{Name: "stale", Available: true, CollectedAt: now.Add(-2 * time.Minute)},
	}, config, now)

	if info, ok := health.Sources["stale"]; !ok {
		t.Fatal("missing stale source")
	} else if info.ReasonCode != ReasonHealthSourceStale {
		t.Errorf("ReasonCode = %q, want %q", info.ReasonCode, ReasonHealthSourceStale)
	}

	// Test healthy source gets OK reason code
	health = ComputeSourceHealth([]AdapterResult{
		{Name: "healthy", Available: true, CollectedAt: now.Add(-5 * time.Second)},
	}, config, now)

	if info, ok := health.Sources["healthy"]; !ok {
		t.Fatal("missing healthy source")
	} else if info.ReasonCode != ReasonHealthOK {
		t.Errorf("ReasonCode = %q, want %q", info.ReasonCode, ReasonHealthOK)
	}
}

var errTest = &testError{}

type testError struct{}

func (e *testError) Error() string { return "test error" }
