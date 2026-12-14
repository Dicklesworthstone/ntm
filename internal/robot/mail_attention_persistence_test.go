package robot

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Dicklesworthstone/ntm/internal/agentmail"
	"github.com/Dicklesworthstone/ntm/internal/state"
)

var errMailAttentionWrite = errors.New("injected mail attention persistence failure")

type mailAttentionFailingStore struct {
	*state.Store
	fail atomic.Bool
}

func (s *mailAttentionFailingStore) AppendAttentionEventDeduplicated(event *state.StoredAttentionEvent, window time.Duration) (int64, bool, error) {
	if s.fail.Load() {
		return 0, false, errMailAttentionWrite
	}
	return s.Store.AppendAttentionEventDeduplicated(event, window)
}

func TestMailAttentionRefreshRejectsUncommittedBaselineAndRetries(t *testing.T) {
	t.Parallel()
	project := t.TempDir()
	store := &mailAttentionFailingStore{Store: newTestAttentionStore(t)}
	store.fail.Store(true)
	feed := NewAttentionFeed(AttentionFeedConfig{JournalSize: 100, RetentionPeriod: time.Hour, RetryInterval: time.Hour}, WithAttentionStore(store))
	t.Cleanup(feed.Stop)
	messages := []agentmail.InboxMessage{
		{ID: 11, From: "GreenStone", Subject: "Existing unread and unacknowledged", AckRequired: true},
		{ID: 12, From: "GreenStone", Subject: "Existing unread"},
	}
	fetch := func(context.Context, agentmail.FetchInboxOptions) (*agentmail.InboxPage, error) {
		return &agentmail.InboxPage{Messages: messages}, nil
	}
	refresh := func(ctx context.Context, target *AttentionFeed) (string, error) {
		return project, refreshMailAttentionInboxes(ctx, target, project, []string{"BlueLake"}, fetch)
	}
	waiter := attentionWaitState{mailTo: "BlueLake"}
	if err := waiter.refreshMail(t.Context(), feed, refresh); !errors.Is(err, errMailAttentionWrite) {
		t.Fatalf("failed publication was accepted as a mail baseline: %v", err)
	}
	if waiter.verifiedProjectDir != "" {
		t.Fatal("failed baseline advanced the wait's verified observation")
	}
	if events, cursor, err := feed.Replay(0, 100); err != nil || len(events) != 0 || cursor != 0 {
		t.Fatalf("failed publication advanced replay: events=%+v cursor=%d err=%v", events, cursor, err)
	}
	if stats := feed.Stats(); stats.PendingWrites != 3 {
		t.Fatalf("failed observations were not retained exactly once: %+v", stats)
	}
	// Suppressing a still-queued duplicate is not successful persistence.
	if err := waiter.refreshMail(t.Context(), feed, refresh); !errors.Is(err, ErrAttentionPersistencePending) {
		t.Fatalf("queued duplicates established a successful baseline: %v", err)
	}
	if stats := feed.Stats(); stats.PendingWrites != 3 || stats.NewestCursor != 0 {
		t.Fatalf("retry duplicated queued messages or invented progress: %+v", stats)
	}
	store.fail.Store(false)
	feed.retryPendingWrites(false)
	if err := waiter.refreshMail(t.Context(), feed, refresh); err != nil {
		t.Fatalf("committed duplicates should permit baseline recovery: %v", err)
	}
	_, baseline, err := feed.Replay(-1, 1)
	if err != nil || baseline != 3 || waiter.verifiedProjectDir != canonicalAttentionProject(project) {
		t.Fatalf("recovered baseline is not the committed inbox: cursor=%d state=%+v err=%v", baseline, waiter, err)
	}
	// A new process must distinguish a durable duplicate from write failure
	// even without this feed's in-memory cooldown cache.
	restarted := NewAttentionFeed(AttentionFeedConfig{JournalSize: 100, RetentionPeriod: time.Hour}, WithAttentionStore(store))
	t.Cleanup(restarted.Stop)
	if err := refreshMailAttentionInboxes(t.Context(), restarted, project, []string{"BlueLake"}, fetch); err != nil {
		t.Fatalf("durably deduplicated inbox was reported as a failure: %v", err)
	}
	if cursor, err := store.GetLatestEventCursor(); err != nil || cursor != baseline {
		t.Fatalf("baseline retry duplicated old mail: cursor=%d err=%v", cursor, err)
	}
	messages = append(messages, agentmail.InboxMessage{ID: 13, From: "GreenStone", Subject: "Arrived after the baseline"})
	if err := waiter.refreshMail(t.Context(), feed, refresh); err != nil {
		t.Fatal(err)
	}
	result := checkAttentionConditionsWithFeedAndState(feed, []string{WaitConditionMailPending}, baseline, "", "operator", &waiter)
	if result == nil || !result.Met || result.TriggerEvent == nil || fmt.Sprint(result.TriggerEvent.Details["message_id"]) != "13" {
		t.Fatalf("old mail woke the recovered baseline or new mail was lost: %+v", result)
	}
}

func TestMailAttentionCommittedDuplicateIgnoresUnrelatedQueuedWrite(t *testing.T) {
	t.Parallel()
	project := t.TempDir()
	store := &mailAttentionFailingStore{Store: newTestAttentionStore(t)}
	feed := NewAttentionFeed(AttentionFeedConfig{JournalSize: 100, RetentionPeriod: time.Hour, RetryInterval: time.Hour}, WithAttentionStore(store))
	t.Cleanup(feed.Stop)
	if _, err := feed.publishMailPending(project, "Sender", "BlueLake", "Already durable", 11, ""); err != nil {
		t.Fatal(err)
	}
	store.fail.Store(true)
	if _, err := feed.publishMailPending(project, "Sender", "OtherRecipient", "Unrelated outage", 12, ""); !errors.Is(err, errMailAttentionWrite) {
		t.Fatalf("failed write was not reported: %v", err)
	}
	if err := refreshMailAttentionInboxes(t.Context(), feed, project, []string{"BlueLake"}, func(context.Context, agentmail.FetchInboxOptions) (*agentmail.InboxPage, error) {
		return &agentmail.InboxPage{Messages: []agentmail.InboxMessage{{ID: 11, From: "Sender", Subject: "Already durable"}}}, nil
	}); err != nil {
		t.Fatalf("an unrelated persistence counter poisoned a committed duplicate: %v", err)
	}
	store.fail.Store(false)
	feed.retryPendingWrites(false)
}

func TestMailAttentionRefreshReportsStoppedPublisher(t *testing.T) {
	t.Parallel()
	feed := newTestAttentionFeed(t)
	feed.Stop()
	err := refreshMailAttentionInboxes(t.Context(), feed, t.TempDir(), []string{"BlueLake"}, func(context.Context, agentmail.FetchInboxOptions) (*agentmail.InboxPage, error) {
		return &agentmail.InboxPage{Messages: []agentmail.InboxMessage{{ID: 11, AckRequired: true}, {ID: 12, AckRequired: true}}}, nil
	})
	if !errors.Is(err, ErrAttentionFeedStopped) {
		t.Fatalf("stopped publisher accepted an observed inbox: %v", err)
	}
}

func TestMailAttentionRecipientUsesStandaloneSessionCredential(t *testing.T) {
	if runIsolatedRobotTest(t) {
		return
	}
	isolateSpawnIdentityStorage(t)
	t.Setenv("AGENT_MAIL_URL", "")
	t.Setenv("AGENT_MAIL_TOKEN", "")
	project := canonicalAttentionProject(t.TempDir())
	if err := agentmail.SaveSessionAgent("standalone-operator", project, &agentmail.SessionAgentInfo{
		AgentName: "BlueLake", ProjectKey: project, RegistrationToken: "saved-operator-token",
		RegisteredAt: time.Now().UTC(), LastActiveAt: time.Now().UTC(),
	}); err != nil {
		t.Fatal(err)
	}
	var calls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var request struct {
			ID     json.RawMessage `json:"id"`
			Method string          `json:"method"`
			Params struct {
				Name      string         `json:"name"`
				Arguments map[string]any `json:"arguments"`
			} `json:"params"`
		}
		if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
			t.Errorf("decode recipient inbox request: %v", err)
			http.Error(w, "invalid request", http.StatusBadRequest)
			return
		}
		calls.Add(1)
		args := request.Params.Arguments
		if request.Method != "tools/call" || request.Params.Name != "fetch_inbox" ||
			args["project_key"] != project || args["agent_name"] != "BlueLake" ||
			args["registration_token"] != "saved-operator-token" || args["mark_read"] != false || args["include_bodies"] == true {
			t.Errorf("recipient refresh did not use only the saved read-only identity: method=%s tool=%s", request.Method, request.Params.Name)
			http.Error(w, "unexpected inbox request", http.StatusBadRequest)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"jsonrpc": "2.0", "id": request.ID,
			"result": []any{map[string]any{"id": 11, "from": "GreenStone", "subject": "Standalone operator mail"}}})
	}))
	t.Cleanup(server.Close)
	configPath := filepath.Join(t.TempDir(), "mail.toml")
	if err := os.WriteFile(configPath, []byte(fmt.Sprintf("[agent_mail]\nenabled = true\nurl = %q\n", server.URL+"/")), 0600); err != nil {
		t.Fatal(err)
	}
	feed := newTestAttentionFeed(t)
	if err := RefreshMailRecipientAttention(t.Context(), feed, project, "BlueLake", configPath); err != nil {
		t.Fatalf("standalone saved identity could not read its inbox: %v", err)
	}
	if calls.Load() != 1 {
		t.Fatalf("recipient observation made %d calls, want one read-only inbox request", calls.Load())
	}
	if events, _, err := feed.Replay(0, 100); err != nil || len(events) != 1 || events[0].Details["to"] != "BlueLake" {
		t.Fatalf("standalone recipient mail was not published: %+v, %v", events, err)
	}
}
