package agentmail

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/Dicklesworthstone/ntm/internal/bd"
)

type fakeAMClient struct {
	available           bool
	availabilityErr     error
	availabilityCalls   int
	availabilityStarted chan struct{}
	inboxResponses      [][]InboxMessage
	inboxErrors         []error
	fetchCalls          int

	sendCalls []SendMessageOptions
	sendErr   error

	readCalls []int
	markErr   error
	ackCalls  []int
	ackErr    error

	getMessageCalls []int
	getMessageErr   error
}

func (f *fakeAMClient) IsAvailableContext(ctx context.Context) bool {
	f.availabilityCalls++
	if f.availabilityStarted != nil {
		select {
		case f.availabilityStarted <- struct{}{}:
		case <-ctx.Done():
			return false
		}
		<-ctx.Done()
		return false
	}
	return f.available
}

func (f *fakeAMClient) LastAvailabilityError() error { return f.availabilityErr }

func (f *fakeAMClient) GetMessage(ctx context.Context, projectKey string, messageID int) (*Message, error) {
	f.getMessageCalls = append(f.getMessageCalls, messageID)
	if f.getMessageErr != nil {
		return nil, f.getMessageErr
	}

	// Try to find in inbox responses
	for _, response := range f.inboxResponses {
		for _, msg := range response {
			if msg.ID == messageID {
				return &Message{
					ID:        msg.ID,
					From:      msg.From,
					Subject:   msg.Subject,
					BodyMD:    msg.BodyMD,
					CreatedTS: msg.CreatedTS,
				}, nil
			}
		}
	}

	return nil, ErrMessageNotFound
}

func (f *fakeAMClient) FetchInbox(ctx context.Context, opts FetchInboxOptions) ([]InboxMessage, error) {
	f.fetchCalls++
	if len(f.inboxResponses) == 0 {
		if len(f.inboxErrors) > 0 {
			return nil, f.inboxErrors[0]
		}
		return nil, nil
	}
	idx := f.fetchCalls - 1
	if idx >= len(f.inboxResponses) {
		idx = len(f.inboxResponses) - 1
	}
	var err error
	if len(f.inboxErrors) > 0 {
		if idx < len(f.inboxErrors) {
			err = f.inboxErrors[idx]
		} else {
			err = f.inboxErrors[len(f.inboxErrors)-1]
		}
	}
	return f.inboxResponses[idx], err
}

func (f *fakeAMClient) SendMessage(ctx context.Context, opts SendMessageOptions) (*SendResult, error) {
	f.sendCalls = append(f.sendCalls, opts)
	if f.sendErr != nil {
		return nil, f.sendErr
	}
	return &SendResult{}, nil
}

func (f *fakeAMClient) MarkMessageRead(ctx context.Context, projectKey, agentName string, messageID int) (*MessageReadResult, error) {
	f.readCalls = append(f.readCalls, messageID)
	if f.markErr != nil {
		return nil, f.markErr
	}
	return &MessageReadResult{MessageID: messageID, Read: true}, nil
}

func (f *fakeAMClient) AcknowledgeMessage(ctx context.Context, projectKey, agentName string, messageID int) (*MessageAckResult, error) {
	f.ackCalls = append(f.ackCalls, messageID)
	if f.ackErr != nil {
		return nil, f.ackErr
	}
	return &MessageAckResult{MessageID: messageID, Acknowledged: true}, nil
}

type fakeBDClient struct {
	inbox      []bd.Message
	inboxErr   error
	inboxCalls int

	sendCalls []bdSendCall
	sendErr   error

	readMessages map[string]*bd.Message
	readErr      error
	readCalls    []string

	ackCalls []string
	ackErr   error
}

type bdSendCall struct {
	to   string
	body string
}

func (f *fakeBDClient) Send(ctx context.Context, to, body string) error {
	f.sendCalls = append(f.sendCalls, bdSendCall{to: to, body: body})
	return f.sendErr
}

func (f *fakeBDClient) Inbox(ctx context.Context, unreadOnly, urgentOnly bool) ([]bd.Message, error) {
	f.inboxCalls++
	return f.inbox, f.inboxErr
}

func (f *fakeBDClient) Read(ctx context.Context, id string) (*bd.Message, error) {
	f.readCalls = append(f.readCalls, id)
	if f.readErr != nil {
		return nil, f.readErr
	}
	msg, ok := f.readMessages[id]
	if !ok {
		return nil, ErrMessageNotFound
	}
	return msg, nil
}

func (f *fakeBDClient) Ack(ctx context.Context, id string) error {
	f.ackCalls = append(f.ackCalls, id)
	return f.ackErr
}

func TestUnifiedMessengerInbox_MergesAndSorts(t *testing.T) {
	now := time.Now()
	am := &fakeAMClient{
		available: true,
		inboxResponses: [][]InboxMessage{{
			{ID: 1, From: "alice", Subject: "AM-1", BodyMD: "hello", CreatedTS: FlexTime{now.Add(-2 * time.Minute)}},
			{ID: 2, From: "bob", Subject: "AM-2", BodyMD: "world", CreatedTS: FlexTime{now.Add(-4 * time.Minute)}},
		}},
	}
	bdClient := &fakeBDClient{
		inbox: []bd.Message{
			{ID: "99", From: "charlie", Body: "bd-msg", Timestamp: now.Add(-1 * time.Minute)},
		},
	}

	unified := &UnifiedMessenger{
		amClient:   am,
		bdClient:   bdClient,
		projectKey: "proj",
		agentName:  "agent",
	}

	msgs, err := unified.Inbox(context.Background())
	if err != nil {
		t.Fatalf("Inbox() error: %v", err)
	}
	if len(msgs) != 3 {
		t.Fatalf("Inbox() returned %d messages, want 3", len(msgs))
	}
	if msgs[0].ID != "bd-99" || msgs[0].Channel != "bd" {
		t.Fatalf("expected newest message to be bd-99, got %s (%s)", msgs[0].ID, msgs[0].Channel)
	}
	if msgs[1].ID != "am-1" || msgs[2].ID != "am-2" {
		t.Fatalf("unexpected order: %s, %s", msgs[1].ID, msgs[2].ID)
	}
}

func TestUnifiedMessengerInboxDistinguishesEmptyUnavailableAndPartialResults(t *testing.T) {
	amErr := errors.New("agent mail inbox rejected the identity")
	bdErr := errors.New("bd inbox query failed")
	healthErr := errors.New("mail health endpoint refused the credential")
	message := InboxMessage{ID: 42, From: "BlueLake", Subject: "Keep this message", CreatedTS: FlexTime{time.Now()}}
	tests := []struct {
		name         string
		am           *fakeAMClient
		bd           *fakeBDClient
		wantIDs      []string
		wantErrors   []error
		wantErrorMsg string
	}{
		{name: "confirmed empty inbox", am: &fakeAMClient{available: true}},
		{name: "no configured channels", wantErrorMsg: "no message channels configured"},
		{name: "unavailable agent mail", am: &fakeAMClient{availabilityErr: healthErr}, wantErrors: []error{ErrServerUnavailable, healthErr}},
		{name: "failed agent mail query", am: &fakeAMClient{available: true, inboxErrors: []error{amErr}}, wantErrors: []error{amErr}},
		{
			name:    "healthy bd messages survive failed agent mail",
			am:      &fakeAMClient{available: true, inboxErrors: []error{amErr}},
			bd:      &fakeBDClient{inbox: []bd.Message{{ID: "kept", Body: "Still available"}}},
			wantIDs: []string{"bd-kept"}, wantErrors: []error{amErr},
		},
		{
			name:    "healthy bd messages survive unavailable agent mail",
			am:      &fakeAMClient{availabilityErr: healthErr},
			bd:      &fakeBDClient{inbox: []bd.Message{{ID: "kept", Body: "Still available"}}},
			wantIDs: []string{"bd-kept"}, wantErrors: []error{ErrServerUnavailable, healthErr},
		},
		{
			name:    "healthy agent mail messages survive failed bd",
			am:      &fakeAMClient{available: true, inboxResponses: [][]InboxMessage{{message}}},
			bd:      &fakeBDClient{inboxErr: bdErr},
			wantIDs: []string{"am-42"}, wantErrors: []error{bdErr},
		},
		{
			name:    "healthy agent mail messages survive bd cancellation",
			am:      &fakeAMClient{available: true, inboxResponses: [][]InboxMessage{{message}}},
			bd:      &fakeBDClient{inboxErr: context.Canceled},
			wantIDs: []string{"am-42"}, wantErrors: []error{context.Canceled},
		},
		{
			name:       "both channel errors remain inspectable",
			am:         &fakeAMClient{available: true, inboxErrors: []error{amErr}},
			bd:         &fakeBDClient{inboxErr: bdErr},
			wantErrors: []error{amErr, bdErr},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			messenger := &UnifiedMessenger{projectKey: "proj", agentName: "agent"}
			if tt.am != nil {
				messenger.amClient = tt.am
			}
			if tt.bd != nil {
				messenger.bdClient = tt.bd
			}
			messages, err := messenger.Inbox(context.Background())
			if len(tt.wantErrors) == 0 && tt.wantErrorMsg == "" && err != nil {
				t.Fatalf("Inbox() error = %v, want success", err)
			}
			if tt.wantErrorMsg != "" && (err == nil || err.Error() != tt.wantErrorMsg) {
				t.Fatalf("Inbox() error = %v, want %q", err, tt.wantErrorMsg)
			}
			for _, cause := range tt.wantErrors {
				if !errors.Is(err, cause) {
					t.Errorf("Inbox() error = %v, want wrapped %v", err, cause)
				}
			}
			if messages == nil {
				t.Fatal("Inbox() returned nil messages, which encodes as null")
			}
			if len(messages) != len(tt.wantIDs) {
				t.Fatalf("Inbox() messages = %+v, want IDs %v", messages, tt.wantIDs)
			}
			for i, id := range tt.wantIDs {
				if messages[i].ID != id {
					t.Errorf("message %d ID = %q, want %q", i, messages[i].ID, id)
				}
			}
		})
	}
}

func TestUnifiedMessengerSend_PrefersAgentMail(t *testing.T) {
	am := &fakeAMClient{available: true}
	bdClient := &fakeBDClient{}

	unified := &UnifiedMessenger{
		amClient:   am,
		bdClient:   bdClient,
		projectKey: "proj",
		agentName:  "agent",
	}

	if err := unified.Send(context.Background(), "target", "subject", "body"); err != nil {
		t.Fatalf("Send() error: %v", err)
	}
	if len(am.sendCalls) != 1 {
		t.Fatalf("expected 1 agent mail send call, got %d", len(am.sendCalls))
	}
	if len(bdClient.sendCalls) != 0 {
		t.Fatalf("expected BD send not called, got %d", len(bdClient.sendCalls))
	}
}

func TestUnifiedMessengerSend_FallsBackToBDWhenNoAgentMail(t *testing.T) {
	bdClient := &fakeBDClient{}
	unified := &UnifiedMessenger{
		bdClient:   bdClient,
		projectKey: "proj",
		agentName:  "agent",
	}

	if err := unified.Send(context.Background(), "target", "subject", "body"); err != nil {
		t.Fatalf("Send() error: %v", err)
	}
	if len(bdClient.sendCalls) != 1 {
		t.Fatalf("expected BD send call, got %d", len(bdClient.sendCalls))
	}
}

func TestUnifiedMessengerRead_AgentMailMarksRead(t *testing.T) {
	now := time.Now()
	am := &fakeAMClient{
		available: true,
		inboxResponses: [][]InboxMessage{{
			{ID: 42, From: "alice", Subject: "hello", BodyMD: "body", CreatedTS: FlexTime{now}},
		}},
	}

	unified := &UnifiedMessenger{
		amClient:   am,
		projectKey: "proj",
		agentName:  "agent",
	}

	msg, err := unified.Read(context.Background(), "am-42")
	if err != nil {
		t.Fatalf("Read() error: %v", err)
	}
	if msg.ID != "am-42" || msg.Channel != "agentmail" {
		t.Fatalf("unexpected message: %+v", msg)
	}
	if len(am.getMessageCalls) != 1 || am.getMessageCalls[0] != 42 {
		t.Fatalf("expected GetMessage called with 42, got %+v", am.getMessageCalls)
	}
	if len(am.readCalls) != 1 || am.readCalls[0] != 42 {
		t.Fatalf("expected MarkMessageRead called with 42, got %+v", am.readCalls)
	}
}

func TestUnifiedMessengerRead_AgentMailGetFailureDoesNotReadInbox(t *testing.T) {
	getErr := errors.New("not implemented")
	am := &fakeAMClient{
		available:     true,
		getMessageErr: getErr,
	}

	unified := &UnifiedMessenger{
		amClient:   am,
		projectKey: "proj",
		agentName:  "agent",
	}

	_, err := unified.Read(context.Background(), "am-99")
	if !errors.Is(err, getErr) {
		t.Fatalf("Read() error = %v, want wrapped %v", err, getErr)
	}
	if am.fetchCalls != 0 {
		t.Fatalf("FetchInbox calls = %d, want none because it marks unrelated messages read", am.fetchCalls)
	}
}

func TestUnifiedMessengerAck_BD(t *testing.T) {
	bdClient := &fakeBDClient{}
	unified := &UnifiedMessenger{
		bdClient:   bdClient,
		projectKey: "proj",
		agentName:  "agent",
	}

	if err := unified.Ack(context.Background(), "bd-abc"); err != nil {
		t.Fatalf("Ack() error: %v", err)
	}
	if len(bdClient.ackCalls) != 1 || bdClient.ackCalls[0] != "abc" {
		t.Fatalf("expected BD ack for abc, got %+v", bdClient.ackCalls)
	}
}

func TestUnifiedMessengerSendDoesNotReplayFailedAgentMailThroughAnotherChannel(t *testing.T) {
	for _, withBD := range []bool{false, true} {
		name := "agent mail only"
		if withBD {
			name = "alternate channel configured"
		}
		t.Run(name, func(t *testing.T) {
			// A response failure does not prove that the server did not deliver
			// the message. Sending again through BD could duplicate the work.
			sendErr := errors.New("connection lost after delivery")
			am := &fakeAMClient{available: true, sendErr: sendErr}
			bdClient := &fakeBDClient{}
			messenger := &UnifiedMessenger{amClient: am, projectKey: "proj", agentName: "agent"}
			if withBD {
				messenger.bdClient = bdClient
			}
			err := messenger.Send(context.Background(), "target", "subject", "body")
			if !errors.Is(err, sendErr) {
				t.Fatalf("Send() error = %v, want wrapped %v", err, sendErr)
			}
			if len(am.sendCalls) != 1 || len(bdClient.sendCalls) != 0 {
				t.Fatalf("Send() calls: agent mail=%d bd=%d, want 1 and 0", len(am.sendCalls), len(bdClient.sendCalls))
			}
		})
	}
}

func TestUnifiedMessengerReadPreservesContentAndReadReceiptFailure(t *testing.T) {
	for _, cause := range []error{ErrUnauthorized, context.Canceled, context.DeadlineExceeded} {
		t.Run(cause.Error(), func(t *testing.T) {
			am := &fakeAMClient{
				available: true,
				markErr:   cause,
				inboxResponses: [][]InboxMessage{{
					{ID: 42, From: "BlueLake", Subject: "Recovery instructions", BodyMD: "Keep the checkpoint"},
				}},
			}
			messenger := &UnifiedMessenger{amClient: am, projectKey: "proj", agentName: "agent"}
			message, err := messenger.Read(context.Background(), "am-42")
			if !errors.Is(err, cause) {
				t.Fatalf("Read() error = %v, want wrapped %v", err, cause)
			}
			if message == nil || message.ID != "am-42" || message.Body != "Keep the checkpoint" {
				t.Fatalf("Read() lost successfully fetched content: %+v", message)
			}
			if len(am.getMessageCalls) != 1 || len(am.readCalls) != 1 || am.fetchCalls != 0 {
				t.Fatalf("Read() retried or fetched unrelated messages: %+v", am)
			}
		})
	}
}

func TestUnifiedMessengerUnavailableOperationsPreserveDiagnostic(t *testing.T) {
	tests := []struct {
		name string
		call func(*UnifiedMessenger) error
	}{
		{name: "send", call: func(m *UnifiedMessenger) error { return m.Send(context.Background(), "target", "subject", "body") }},
		{name: "read", call: func(m *UnifiedMessenger) error { _, err := m.Read(context.Background(), "am-42"); return err }},
		{name: "ack", call: func(m *UnifiedMessenger) error { return m.Ack(context.Background(), "am-42") }},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cause := errors.New("health endpoint failed")
			am := &fakeAMClient{availabilityErr: cause}
			err := tt.call(&UnifiedMessenger{amClient: am})
			if !errors.Is(err, ErrServerUnavailable) || !errors.Is(err, cause) {
				t.Fatalf("%s error = %v, want unavailable with diagnostic", tt.name, err)
			}
			if len(am.sendCalls)+len(am.getMessageCalls)+len(am.readCalls)+len(am.ackCalls) != 0 {
				t.Fatalf("operation was attempted while unavailable: %+v", am)
			}
		})
	}
}

func TestUnifiedMessengerRead_InvalidID(t *testing.T) {
	unified := &UnifiedMessenger{}
	if _, err := unified.Read(context.Background(), "x"); err == nil {
		t.Fatal("expected error for invalid message id")
	}
	if _, err := unified.Read(context.Background(), "zz-123"); err == nil {
		t.Fatal("expected error for unknown message channel")
	}
}

func TestUnifiedMessengerRead_RejectsMalformedChannelPrefixes(t *testing.T) {
	am := &fakeAMClient{available: true}
	bdClient := &fakeBDClient{readMessages: map[string]*bd.Message{"abc": {ID: "abc"}}}
	unified := &UnifiedMessenger{amClient: am, bdClient: bdClient}

	for _, id := range []string{"amx42", "bdxabc"} {
		if _, err := unified.Read(context.Background(), id); err == nil {
			t.Fatalf("Read(%q) error = nil, want malformed ID error", id)
		}
	}
	if len(am.getMessageCalls) != 0 {
		t.Fatalf("GetMessage called for malformed ID: %+v", am.getMessageCalls)
	}
	if len(bdClient.readCalls) != 0 {
		t.Fatalf("BD Read called for malformed ID: %+v", bdClient.readCalls)
	}
}

func TestUnifiedMessengerRead_BD(t *testing.T) {
	bdClient := &fakeBDClient{
		readMessages: map[string]*bd.Message{
			"abc": {ID: "abc", From: "delta", Body: "hi", Timestamp: time.Now()},
		},
	}
	unified := &UnifiedMessenger{
		bdClient:   bdClient,
		projectKey: "proj",
		agentName:  "agent",
	}

	msg, err := unified.Read(context.Background(), "bd-abc")
	if err != nil {
		t.Fatalf("Read() error: %v", err)
	}
	if msg.Channel != "bd" || msg.ID != "bd-abc" {
		t.Fatalf("unexpected message: %+v", msg)
	}
}

func TestUnifiedMessengerAck_AgentMail(t *testing.T) {
	am := &fakeAMClient{available: true}
	unified := &UnifiedMessenger{
		amClient:   am,
		projectKey: "proj",
		agentName:  "agent",
	}

	if err := unified.Ack(context.Background(), "am-7"); err != nil {
		t.Fatalf("Ack() error: %v", err)
	}
	if len(am.ackCalls) != 1 || am.ackCalls[0] != 7 {
		t.Fatalf("expected agent mail ack for 7, got %+v", am.ackCalls)
	}
}

func TestUnifiedMessengerAck_InvalidID(t *testing.T) {
	unified := &UnifiedMessenger{}
	if err := unified.Ack(context.Background(), "bad"); err == nil {
		t.Fatal("expected error for invalid id")
	}
	if err := unified.Ack(context.Background(), "zz-123"); err == nil {
		t.Fatal("expected error for unknown channel")
	}
}

func TestUnifiedMessengerAck_RejectsMalformedChannelPrefixes(t *testing.T) {
	am := &fakeAMClient{available: true}
	bdClient := &fakeBDClient{}
	unified := &UnifiedMessenger{amClient: am, bdClient: bdClient}

	for _, id := range []string{"amx42", "bdxabc"} {
		if err := unified.Ack(context.Background(), id); err == nil {
			t.Fatalf("Ack(%q) error = nil, want malformed ID error", id)
		}
	}
	if len(am.ackCalls) != 0 {
		t.Fatalf("Agent Mail acknowledge called for malformed ID: %+v", am.ackCalls)
	}
	if len(bdClient.ackCalls) != 0 {
		t.Fatalf("BD acknowledge called for malformed ID: %+v", bdClient.ackCalls)
	}
}

func TestUnifiedMessengerRejectsPreCanceledContextsBeforeChannelWork(t *testing.T) {
	tests := []struct {
		name string
		call func(*UnifiedMessenger, context.Context) error
	}{
		{
			name: "inbox",
			call: func(m *UnifiedMessenger, ctx context.Context) error {
				_, err := m.Inbox(ctx)
				return err
			},
		},
		{
			name: "send",
			call: func(m *UnifiedMessenger, ctx context.Context) error {
				return m.Send(ctx, "target", "subject", "body")
			},
		},
		{
			name: "read",
			call: func(m *UnifiedMessenger, ctx context.Context) error {
				_, err := m.Read(ctx, "am-1")
				return err
			},
		},
		{
			name: "ack",
			call: func(m *UnifiedMessenger, ctx context.Context) error {
				return m.Ack(ctx, "am-1")
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			am := &fakeAMClient{available: true}
			bdClient := &fakeBDClient{}
			messenger := &UnifiedMessenger{
				amClient:   am,
				bdClient:   bdClient,
				projectKey: "proj",
				agentName:  "agent",
			}
			ctx, cancel := context.WithCancel(context.Background())
			cancel()

			err := tt.call(messenger, ctx)
			if !errors.Is(err, context.Canceled) {
				t.Fatalf("operation error = %v, want context.Canceled", err)
			}
			assertNoUnifiedChannelCalls(t, am, bdClient)
		})
	}
}

func TestUnifiedMessengerRejectsNilContextsBeforeChannelWork(t *testing.T) {
	tests := []struct {
		name string
		call func(*UnifiedMessenger) error
	}{
		{
			name: "inbox",
			call: func(m *UnifiedMessenger) error {
				_, err := m.Inbox(nil)
				return err
			},
		},
		{
			name: "send",
			call: func(m *UnifiedMessenger) error {
				return m.Send(nil, "target", "subject", "body")
			},
		},
		{
			name: "read",
			call: func(m *UnifiedMessenger) error {
				_, err := m.Read(nil, "am-1")
				return err
			},
		},
		{
			name: "ack",
			call: func(m *UnifiedMessenger) error {
				return m.Ack(nil, "am-1")
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			am := &fakeAMClient{available: true}
			bdClient := &fakeBDClient{}
			messenger := &UnifiedMessenger{
				amClient:   am,
				bdClient:   bdClient,
				projectKey: "proj",
				agentName:  "agent",
			}

			if err := tt.call(messenger); err == nil {
				t.Fatal("operation succeeded with a nil context")
			}
			assertNoUnifiedChannelCalls(t, am, bdClient)
		})
	}
}

func TestUnifiedMessengerSend_CancelDuringAvailabilityDoesNotFallBack(t *testing.T) {
	started := make(chan struct{})
	am := &fakeAMClient{
		available:           true,
		availabilityStarted: started,
	}
	bdClient := &fakeBDClient{}
	messenger := &UnifiedMessenger{
		amClient:   am,
		bdClient:   bdClient,
		projectKey: "proj",
		agentName:  "agent",
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	result := make(chan error, 1)
	go func() {
		result <- messenger.Send(ctx, "target", "subject", "body")
	}()

	select {
	case <-started:
	case <-time.After(time.Second):
		t.Fatal("availability check did not start")
	}
	cancel()

	select {
	case err := <-result:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("Send() error = %v, want context.Canceled", err)
		}
	case <-time.After(time.Second):
		t.Fatal("Send() did not return after cancellation")
	}
	if len(am.sendCalls) != 0 {
		t.Fatalf("agent mail send called after canceled availability check: %d", len(am.sendCalls))
	}
	if len(bdClient.sendCalls) != 0 {
		t.Fatalf("BD fallback called after cancellation: %d", len(bdClient.sendCalls))
	}
}

func TestUnifiedMessengerInbox_PreservesFetchCancellation(t *testing.T) {
	am := &fakeAMClient{available: true, inboxErrors: []error{context.Canceled}}
	bdClient := &fakeBDClient{}
	messenger := &UnifiedMessenger{amClient: am, bdClient: bdClient}

	messages, err := messenger.Inbox(context.Background())
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("Inbox() error = %v, want context.Canceled", err)
	}
	if messages == nil || len(messages) != 0 {
		t.Fatalf("Inbox() messages = %+v, want a non-nil empty array on cancellation", messages)
	}
	if bdClient.inboxCalls != 0 {
		t.Fatalf("BD fallback called after canceled inbox fetch: %d", bdClient.inboxCalls)
	}
}

func TestUnifiedMessengerSend_PreservesSendCancellation(t *testing.T) {
	am := &fakeAMClient{available: true, sendErr: context.DeadlineExceeded}
	bdClient := &fakeBDClient{}
	messenger := &UnifiedMessenger{amClient: am, bdClient: bdClient}

	err := messenger.Send(context.Background(), "target", "subject", "body")
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("Send() error = %v, want context.DeadlineExceeded", err)
	}
	if len(bdClient.sendCalls) != 0 {
		t.Fatalf("BD fallback called after canceled send: %d", len(bdClient.sendCalls))
	}
}

func TestUnifiedMessengerRead_PreservesGetCancellation(t *testing.T) {
	am := &fakeAMClient{available: true, getMessageErr: context.Canceled}
	messenger := &UnifiedMessenger{amClient: am}

	_, err := messenger.Read(context.Background(), "am-42")
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("Read() error = %v, want context.Canceled", err)
	}
	if am.fetchCalls != 0 {
		t.Fatalf("inbox fallback called after canceled get: %d", am.fetchCalls)
	}
}

func TestUnifiedMessengerAck_PreservesAcknowledgeCancellation(t *testing.T) {
	am := &fakeAMClient{available: true, ackErr: context.DeadlineExceeded}
	messenger := &UnifiedMessenger{amClient: am}

	err := messenger.Ack(context.Background(), "am-7")
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("Ack() error = %v, want context.DeadlineExceeded", err)
	}
}

func assertNoUnifiedChannelCalls(t *testing.T, am *fakeAMClient, bdClient *fakeBDClient) {
	t.Helper()
	if am.availabilityCalls != 0 || am.fetchCalls != 0 || len(am.sendCalls) != 0 ||
		len(am.getMessageCalls) != 0 || len(am.readCalls) != 0 || len(am.ackCalls) != 0 {
		t.Fatalf("agent mail was called: %+v", am)
	}
	if bdClient.inboxCalls != 0 || len(bdClient.sendCalls) != 0 ||
		len(bdClient.readCalls) != 0 || len(bdClient.ackCalls) != 0 {
		t.Fatalf("BD was called: %+v", bdClient)
	}
}
