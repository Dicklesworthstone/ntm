package agentmail

import (
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// mockMCPHandler returns an http.Handler that dispatches JSON-RPC tools/call
// requests to tool-specific handlers. Each handler receives the raw arguments
// map and returns a JSON-encodable result or an error string.
func mockMCPHandler(t *testing.T, handlers map[string]func(args map[string]interface{}) (interface{}, *JSONRPCError)) http.Handler {
	t.Helper()
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != "POST" {
			t.Errorf("expected POST, got %s", r.Method)
			return
		}

		var req JSONRPCRequest
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			t.Fatalf("decode request: %v", err)
		}

		w.Header().Set("Content-Type", "application/json")

		if req.Method == "tools/call" {
			params, _ := req.Params.(map[string]interface{})
			toolName, _ := params["name"].(string)
			args, _ := params["arguments"].(map[string]interface{})

			handler, ok := handlers[toolName]
			if !ok {
				resp := JSONRPCResponse{
					JSONRPC: "2.0",
					ID:      req.ID,
					Error:   &JSONRPCError{Code: -32601, Message: "unknown tool: " + toolName},
				}
				json.NewEncoder(w).Encode(resp)
				return
			}

			result, rpcErr := handler(args)
			if rpcErr != nil {
				resp := JSONRPCResponse{
					JSONRPC: "2.0",
					ID:      req.ID,
					Error:   rpcErr,
				}
				json.NewEncoder(w).Encode(resp)
				return
			}

			resultJSON, _ := json.Marshal(result)
			resp := JSONRPCResponse{
				JSONRPC: "2.0",
				ID:      req.ID,
				Result:  json.RawMessage(resultJSON),
			}
			json.NewEncoder(w).Encode(resp)
			return
		}

		if req.Method == "resources/read" {
			params, _ := req.Params.(map[string]interface{})
			uri, _ := params["uri"].(string)

			handler, ok := handlers["resource:"+uri]
			if !ok {
				// Default: return not-found style error
				resp := JSONRPCResponse{
					JSONRPC: "2.0",
					ID:      req.ID,
					Error:   &JSONRPCError{Code: -32602, Message: "resource not found: " + uri},
				}
				json.NewEncoder(w).Encode(resp)
				return
			}

			result, rpcErr := handler(nil)
			if rpcErr != nil {
				resp := JSONRPCResponse{
					JSONRPC: "2.0",
					ID:      req.ID,
					Error:   rpcErr,
				}
				json.NewEncoder(w).Encode(resp)
				return
			}

			resultJSON, _ := json.Marshal(result)
			resp := JSONRPCResponse{
				JSONRPC: "2.0",
				ID:      req.ID,
				Result:  json.RawMessage(resultJSON),
			}
			json.NewEncoder(w).Encode(resp)
			return
		}

		resp := JSONRPCResponse{
			JSONRPC: "2.0",
			ID:      req.ID,
			Error:   &JSONRPCError{Code: -32601, Message: "unknown method: " + req.Method},
		}
		json.NewEncoder(w).Encode(resp)
	})
}

func TestEnsureProject(t *testing.T) {
	t.Parallel()

	server := httptest.NewServer(mockMCPHandler(t, map[string]func(args map[string]interface{}) (interface{}, *JSONRPCError){
		"ensure_project": func(args map[string]interface{}) (interface{}, *JSONRPCError) {
			key, _ := args["human_key"].(string)
			return Project{
				ID:       1,
				Slug:     "ntm",
				HumanKey: key,
			}, nil
		},
	}))
	defer server.Close()

	c := NewClient(WithBaseURL(server.URL + "/"))
	project, err := c.EnsureProject(context.Background(), "/data/projects/ntm")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if project.Slug != "ntm" {
		t.Errorf("slug = %q, want ntm", project.Slug)
	}
	if project.HumanKey != "/data/projects/ntm" {
		t.Errorf("human_key = %q, want /data/projects/ntm", project.HumanKey)
	}
}

func TestEnsureProject_Error(t *testing.T) {
	t.Parallel()

	server := httptest.NewServer(mockMCPHandler(t, map[string]func(args map[string]interface{}) (interface{}, *JSONRPCError){
		"ensure_project": func(args map[string]interface{}) (interface{}, *JSONRPCError) {
			return nil, &JSONRPCError{Code: -32000, Message: "project creation failed"}
		},
	}))
	defer server.Close()

	c := NewClient(WithBaseURL(server.URL + "/"))
	_, err := c.EnsureProject(context.Background(), "/bad")
	if err == nil {
		t.Fatal("expected error, got nil")
	}
}

func TestCreateAgentIdentity(t *testing.T) {
	t.Parallel()

	server := httptest.NewServer(mockMCPHandler(t, map[string]func(args map[string]interface{}) (interface{}, *JSONRPCError){
		"create_agent_identity": func(args map[string]interface{}) (interface{}, *JSONRPCError) {
			return Agent{
				ID:      42,
				Name:    "GreenCastle",
				Program: args["program"].(string),
				Model:   args["model"].(string),
			}, nil
		},
	}))
	defer server.Close()

	c := NewClient(WithBaseURL(server.URL + "/"))
	agent, err := c.CreateAgentIdentity(context.Background(), RegisterAgentOptions{
		ProjectKey:      "/test",
		Program:         "claude-code",
		Model:           "opus-4.5",
		Name:            "GreenCastle",
		TaskDescription: "testing",
	})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if agent.Name != "GreenCastle" {
		t.Errorf("name = %q, want GreenCastle", agent.Name)
	}
	if agent.Program != "claude-code" {
		t.Errorf("program = %q, want claude-code", agent.Program)
	}
}

func TestWhois(t *testing.T) {
	t.Parallel()

	server := httptest.NewServer(mockMCPHandler(t, map[string]func(args map[string]interface{}) (interface{}, *JSONRPCError){
		"whois": func(args map[string]interface{}) (interface{}, *JSONRPCError) {
			return Agent{
				ID:              10,
				Name:            args["agent_name"].(string),
				Program:         "claude-code",
				Model:           "opus-4.5",
				TaskDescription: "test coverage",
			}, nil
		},
	}))
	defer server.Close()

	c := NewClient(WithBaseURL(server.URL + "/"))
	agent, err := c.Whois(context.Background(), "/test", "BlueLake", true)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if agent.Name != "BlueLake" {
		t.Errorf("name = %q, want BlueLake", agent.Name)
	}
}

func TestSendMessage(t *testing.T) {
	t.Parallel()

	server := httptest.NewServer(mockMCPHandler(t, map[string]func(args map[string]interface{}) (interface{}, *JSONRPCError){
		"send_message": func(args map[string]interface{}) (interface{}, *JSONRPCError) {
			return SendResult{
				Deliveries: []MessageDelivery{
					{Project: "ntm", Payload: &Message{ID: 100, Subject: args["subject"].(string)}},
				},
				Count: 1,
			}, nil
		},
	}))
	defer server.Close()

	c := NewClient(WithBaseURL(server.URL + "/"))
	convertImages := true
	result, err := c.SendMessage(context.Background(), SendMessageOptions{
		ProjectKey:    "/test",
		SenderName:    "TestAgent",
		To:            []string{"BlueLake"},
		Subject:       "Hello",
		BodyMD:        "Test body",
		CC:            []string{"RedStone"},
		BCC:           []string{"GreenCastle"},
		Importance:    "high",
		AckRequired:   true,
		ThreadID:      "thread-1",
		ConvertImages: &convertImages,
	})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if result.Count != 1 {
		t.Errorf("count = %d, want 1", result.Count)
	}
	if result.Deliveries[0].Payload.Subject != "Hello" {
		t.Errorf("subject = %q, want Hello", result.Deliveries[0].Payload.Subject)
	}
}

func TestReplyMessage(t *testing.T) {
	t.Parallel()

	server := httptest.NewServer(mockMCPHandler(t, map[string]func(args map[string]interface{}) (interface{}, *JSONRPCError){
		"reply_message": func(args map[string]interface{}) (interface{}, *JSONRPCError) {
			return Message{
				ID:      200,
				Subject: "Re: Hello",
				BodyMD:  args["body_md"].(string),
			}, nil
		},
	}))
	defer server.Close()

	c := NewClient(WithBaseURL(server.URL + "/"))
	msg, err := c.ReplyMessage(context.Background(), ReplyMessageOptions{
		ProjectKey:    "/test",
		MessageID:     100,
		SenderName:    "TestAgent",
		BodyMD:        "Reply body",
		To:            []string{"BlueLake"},
		CC:            []string{"RedStone"},
		BCC:           []string{"GreenCastle"},
		SubjectPrefix: "RE:",
	})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if msg.ID != 200 {
		t.Errorf("msg.ID = %d, want 200", msg.ID)
	}
	if msg.BodyMD != "Reply body" {
		t.Errorf("body = %q, want Reply body", msg.BodyMD)
	}
}

func TestMarkMessageRead(t *testing.T) {
	t.Parallel()

	server := httptest.NewServer(mockMCPHandler(t, map[string]func(args map[string]interface{}) (interface{}, *JSONRPCError){
		"mark_message_read": func(args map[string]interface{}) (interface{}, *JSONRPCError) {
			return map[string]interface{}{
				"message_id": args["message_id"],
				"read":       true,
				"read_at":    "2026-01-02T03:04:05Z",
			}, nil
		},
	}))
	defer server.Close()

	c := NewClient(WithBaseURL(server.URL + "/"))
	result, err := c.MarkMessageRead(context.Background(), "/test", "BlueLake", 42)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if result == nil {
		t.Fatal("expected non-nil result")
	}
	if !result.Read {
		t.Fatal("expected read=true")
	}
	if result.MessageID != 42 {
		t.Fatalf("message_id = %d, want 42", result.MessageID)
	}
	if result.ReadAt == nil || result.ReadAt.Time.IsZero() {
		t.Fatal("expected read_at timestamp")
	}
}

func TestAcknowledgeMessage(t *testing.T) {
	t.Parallel()

	server := httptest.NewServer(mockMCPHandler(t, map[string]func(args map[string]interface{}) (interface{}, *JSONRPCError){
		"acknowledge_message": func(args map[string]interface{}) (interface{}, *JSONRPCError) {
			return map[string]interface{}{
				"message_id":      args["message_id"],
				"acknowledged":    true,
				"acknowledged_at": "2026-01-02T03:04:05Z",
				"read_at":         "2026-01-02T03:00:00Z",
			}, nil
		},
	}))
	defer server.Close()

	c := NewClient(WithBaseURL(server.URL + "/"))
	result, err := c.AcknowledgeMessage(context.Background(), "/test", "BlueLake", 42)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if result == nil {
		t.Fatal("expected non-nil result")
	}
	if !result.Acknowledged {
		t.Fatal("expected acknowledged=true")
	}
	if result.MessageID != 42 {
		t.Fatalf("message_id = %d, want 42", result.MessageID)
	}
	if result.AcknowledgedAt == nil || result.AcknowledgedAt.Time.IsZero() {
		t.Fatal("expected acknowledged_at timestamp")
	}
}

func TestRequestContact(t *testing.T) {
	t.Parallel()

	expiresAt := "2026-03-22T12:34:56Z"

	server := httptest.NewServer(mockMCPHandler(t, map[string]func(args map[string]interface{}) (interface{}, *JSONRPCError){
		"request_contact": func(args map[string]interface{}) (interface{}, *JSONRPCError) {
			return ContactRequestResult{
				Status: "pending",
				Link: &ContactLink{
					FromAgent: "TestAgent",
					ToAgent:   "BlueLake",
					Status:    "pending",
				},
				ExpiresTS: &expiresAt,
			}, nil
		},
	}))
	defer server.Close()

	c := NewClient(WithBaseURL(server.URL + "/"))
	result, err := c.RequestContact(context.Background(), RequestContactOptions{
		ProjectKey: "/test",
		FromAgent:  "TestAgent",
		ToAgent:    "BlueLake",
		ToProject:  "/other",
		Reason:     "coordination",
		TTLSeconds: 3600,
	})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if result.Status != "pending" {
		t.Errorf("status = %q, want pending", result.Status)
	}
	if result.Link == nil || result.Link.ToAgent != "BlueLake" {
		t.Fatalf("unexpected link = %#v", result.Link)
	}
	if result.ExpiresTS == nil || *result.ExpiresTS != expiresAt {
		t.Fatalf("expires_ts = %#v, want %q", result.ExpiresTS, expiresAt)
	}
}

func TestRespondContact(t *testing.T) {
	t.Parallel()

	expiresAt := "2026-03-23T00:00:00Z"

	server := httptest.NewServer(mockMCPHandler(t, map[string]func(args map[string]interface{}) (interface{}, *JSONRPCError){
		"respond_contact": func(args map[string]interface{}) (interface{}, *JSONRPCError) {
			return ContactRespondResult{
				Status: "approved",
				Link: &ContactLink{
					FromAgent: "TestAgent",
					ToAgent:   "BlueLake",
					Status:    "approved",
				},
				ExpiresTS: &expiresAt,
			}, nil
		},
	}))
	defer server.Close()

	c := NewClient(WithBaseURL(server.URL + "/"))
	result, err := c.RespondContact(context.Background(), RespondContactOptions{
		ProjectKey: "/test",
		ToAgent:    "BlueLake",
		FromAgent:  "TestAgent",
		Accept:     true,
		TTLSeconds: 7200,
	})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if result.Status != "approved" {
		t.Fatalf("status = %q, want approved", result.Status)
	}
	if result.Link == nil || result.Link.ToAgent != "BlueLake" {
		t.Fatalf("unexpected link = %#v", result.Link)
	}
	if result.ExpiresTS == nil || *result.ExpiresTS != expiresAt {
		t.Fatalf("expires_ts = %#v, want %q", result.ExpiresTS, expiresAt)
	}
}

func TestListContacts(t *testing.T) {
	t.Parallel()

	server := httptest.NewServer(mockMCPHandler(t, map[string]func(args map[string]interface{}) (interface{}, *JSONRPCError){
		"list_contacts": func(args map[string]interface{}) (interface{}, *JSONRPCError) {
			return []ContactLink{
				{FromAgent: "TestAgent", ToAgent: "BlueLake", Status: "approved"},
				{FromAgent: "TestAgent", ToAgent: "RedStone", Status: "pending"},
			}, nil
		},
	}))
	defer server.Close()

	c := NewClient(WithBaseURL(server.URL + "/"))
	contacts, err := c.ListContacts(context.Background(), "/test", "TestAgent")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(contacts) != 2 {
		t.Fatalf("len(contacts) = %d, want 2", len(contacts))
	}
	if contacts[0].ToAgent != "BlueLake" {
		t.Errorf("contacts[0].ToAgent = %q, want BlueLake", contacts[0].ToAgent)
	}
}

func TestSearchMessages(t *testing.T) {
	t.Parallel()

	server := httptest.NewServer(mockMCPHandler(t, map[string]func(args map[string]interface{}) (interface{}, *JSONRPCError){
		"search_messages": func(args map[string]interface{}) (interface{}, *JSONRPCError) {
			return map[string]interface{}{
				"result": []SearchResult{
					{ID: 1, Subject: "Build plan", From: "BlueLake"},
					{ID: 2, Subject: "Build update", From: "RedStone"},
				},
				"assistance": "use recency ranking for recent activity",
			}, nil
		},
	}))
	defer server.Close()

	c := NewClient(WithBaseURL(server.URL + "/"))
	results, err := c.SearchMessages(context.Background(), SearchOptions{
		ProjectKey: "/test",
		Query:      "build",
		Limit:      10,
	})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(results) != 2 {
		t.Fatalf("len(results) = %d, want 2", len(results))
	}
}

func TestSummarizeThread(t *testing.T) {
	t.Parallel()

	var receivedArgs map[string]interface{}
	server := httptest.NewServer(mockMCPHandler(t, map[string]func(args map[string]interface{}) (interface{}, *JSONRPCError){
		"summarize_thread": func(args map[string]interface{}) (interface{}, *JSONRPCError) {
			receivedArgs = args
			return ThreadSummaryResponse{
				ThreadID: args["thread_id"].(string),
				Summary: ThreadSummary{
					Participants: []string{"BlueLake", "RedStone"},
					KeyPoints:    []string{"Discussed build plan"},
					ActionItems:  []string{"Write tests"},
				},
				Examples: []InboxMessage{
					{ID: 1, Subject: "Build plan"},
				},
			}, nil
		},
	}))
	defer server.Close()

	c := NewClient(WithBaseURL(server.URL + "/"))
	trueVal := true
	result, err := c.SummarizeThread(context.Background(), SummarizeThreadOptions{
		ProjectKey:      "/test",
		ThreadID:        "TKT-123",
		IncludeExamples: &trueVal,
		LLMMode:         &trueVal,
		LLMModel:        "opus-4.5",
	})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if result.ThreadID != "TKT-123" {
		t.Errorf("thread_id = %q, want TKT-123", result.ThreadID)
	}
	if len(result.Summary.Participants) != 2 {
		t.Errorf("len(participants) = %d, want 2", len(result.Summary.Participants))
	}
	if len(result.Examples) != 1 {
		t.Fatalf("len(examples) = %d, want 1", len(result.Examples))
	}
	if got, ok := receivedArgs["include_examples"]; !ok {
		t.Fatal("expected include_examples argument to be forwarded")
	} else if got != true {
		t.Fatalf("include_examples = %#v, want true", got)
	}
}

func TestSummarizeThread_ForwardsExplicitFalseLLMMode(t *testing.T) {
	t.Parallel()

	var receivedArgs map[string]interface{}
	server := httptest.NewServer(mockMCPHandler(t, map[string]func(args map[string]interface{}) (interface{}, *JSONRPCError){
		"summarize_thread": func(args map[string]interface{}) (interface{}, *JSONRPCError) {
			receivedArgs = args
			return ThreadSummaryResponse{
				ThreadID: args["thread_id"].(string),
				Summary: ThreadSummary{
					Participants: []string{"BlueLake"},
				},
			}, nil
		},
	}))
	defer server.Close()

	c := NewClient(WithBaseURL(server.URL + "/"))
	falseVal := false
	_, err := c.SummarizeThread(context.Background(), SummarizeThreadOptions{
		ProjectKey:      "/test",
		ThreadID:        "TKT-456",
		IncludeExamples: &falseVal,
		LLMMode:         &falseVal,
	})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if got, ok := receivedArgs["llm_mode"]; !ok {
		t.Fatal("expected llm_mode argument to be forwarded")
	} else if got != false {
		t.Fatalf("llm_mode = %#v, want false", got)
	}
}

func TestSummarizeThread_OmitsIncludeExamplesWhenUnset(t *testing.T) {
	t.Parallel()

	var receivedArgs map[string]interface{}
	server := httptest.NewServer(mockMCPHandler(t, map[string]func(args map[string]interface{}) (interface{}, *JSONRPCError){
		"summarize_thread": func(args map[string]interface{}) (interface{}, *JSONRPCError) {
			receivedArgs = args
			return ThreadSummaryResponse{
				ThreadID: args["thread_id"].(string),
				Summary: ThreadSummary{
					Participants: []string{"BlueLake"},
				},
			}, nil
		},
	}))
	defer server.Close()

	c := NewClient(WithBaseURL(server.URL + "/"))
	_, err := c.SummarizeThread(context.Background(), SummarizeThreadOptions{
		ProjectKey: "/test",
		ThreadID:   "TKT-789",
	})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if _, ok := receivedArgs["include_examples"]; ok {
		t.Fatal("did not expect include_examples argument when unset")
	}
}

func TestReservePaths(t *testing.T) {
	t.Parallel()

	lease := FileReservation{
		ID: 1, ProjectID: 7, PathPattern: "internal/agentmail/*", AgentName: "TestAgent",
		Exclusive: true, Reason: "testing",
		ExpiresTS: FlexTime{Time: time.Date(2099, 1, 1, 0, 0, 0, 0, time.UTC)},
	}
	c := reservationReadbackClient(t, func(_ *http.Request, req JSONRPCRequest) (any, *JSONRPCError) {
		params, _ := req.Params.(map[string]interface{})
		if req.Method == "tools/call" {
			return ReservationResult{Granted: []FileReservation{lease}}, nil
		}
		uri, _ := params["uri"].(string)
		if strings.HasPrefix(uri, "resource://project/") {
			return reservationResourceFixture(`{"id":7,"slug":"test","human_key":"/test"}`), nil
		}
		raw, _ := json.Marshal([]FileReservation{lease})
		return reservationResourceFixture(string(raw)), nil
	})
	result, err := c.ReservePaths(context.Background(), FileReservationOptions{
		ProjectKey: "/test",
		AgentName:  "TestAgent",
		Paths:      []string{"internal/agentmail/*"},
		TTLSeconds: 3600,
		Exclusive:  true,
		Reason:     "testing",
	})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(result.Granted) != 1 {
		t.Fatalf("len(granted) = %d, want 1", len(result.Granted))
	}
	if result.Granted[0].PathPattern != "internal/agentmail/*" {
		t.Errorf("path = %q, want internal/agentmail/*", result.Granted[0].PathPattern)
	}
}

func TestReservePaths_Conflict(t *testing.T) {
	t.Parallel()

	server := httptest.NewServer(mockMCPHandler(t, map[string]func(args map[string]interface{}) (interface{}, *JSONRPCError){
		"file_reservation_paths": func(args map[string]interface{}) (interface{}, *JSONRPCError) {
			return ReservationResult{
				Granted: nil,
				Conflicts: []ReservationConflict{
					{Path: "internal/agentmail/*", Holders: []string{"BlueLake"}},
				},
			}, nil
		},
	}))
	defer server.Close()

	c := NewClient(WithBaseURL(server.URL + "/"))
	result, err := c.ReservePaths(context.Background(), FileReservationOptions{
		ProjectKey: "/test",
		AgentName:  "TestAgent",
		Paths:      []string{"internal/agentmail/*"},
	})
	if err == nil {
		t.Fatal("expected conflict error, got nil")
	}
	if !IsReservationConflict(err) {
		t.Errorf("expected reservation conflict error, got: %v", err)
	}
	if result == nil {
		t.Fatal("expected result even with conflict")
	}
	if len(result.Conflicts) != 1 {
		t.Errorf("len(conflicts) = %d, want 1", len(result.Conflicts))
	}
}

func TestReleaseReservations(t *testing.T) {
	t.Parallel()

	server := httptest.NewServer(mockMCPHandler(t, map[string]func(args map[string]interface{}) (interface{}, *JSONRPCError){
		"release_file_reservations": func(args map[string]interface{}) (interface{}, *JSONRPCError) {
			return map[string]interface{}{"released": 2}, nil
		},
	}))
	defer server.Close()

	c := NewClient(WithBaseURL(server.URL + "/"))
	result, err := c.ReleaseReservations(context.Background(), "/test", "TestAgent", []string{"a/*"}, []int{1, 2})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if result == nil {
		t.Fatal("expected non-nil result")
	}
	if result.Released != 2 {
		t.Fatalf("released = %d, want 2", result.Released)
	}
}

func TestRenewReservations(t *testing.T) {
	t.Parallel()

	server := httptest.NewServer(mockMCPHandler(t, map[string]func(args map[string]interface{}) (interface{}, *JSONRPCError){
		"renew_file_reservations": func(args map[string]interface{}) (interface{}, *JSONRPCError) {
			return RenewReservationsResult{
				Renewed: 1,
				Reservations: []RenewedReservation{
					{ID: 1, PathPattern: "a/*"},
				},
			}, nil
		},
	}))
	defer server.Close()

	c := NewClient(WithBaseURL(server.URL + "/"))
	result, err := c.RenewReservations(context.Background(), RenewReservationsOptions{
		ProjectKey:     "/test",
		AgentName:      "TestAgent",
		ExtendSeconds:  1800,
		ReservationIDs: []int{1},
		Paths:          []string{"a/*"},
	})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if result.Renewed != 1 {
		t.Errorf("renewed = %d, want 1", result.Renewed)
	}
	if len(result.Reservations) != 1 {
		t.Fatalf("len(reservations) = %d, want 1", len(result.Reservations))
	}
	if result.Reservations[0].PathPattern != "a/*" {
		t.Errorf("path_pattern = %q, want %q", result.Reservations[0].PathPattern, "a/*")
	}
}

func TestStartSession(t *testing.T) {
	t.Parallel()

	server := httptest.NewServer(mockMCPHandler(t, map[string]func(args map[string]interface{}) (interface{}, *JSONRPCError){
		"macro_start_session": func(args map[string]interface{}) (interface{}, *JSONRPCError) {
			return SessionStartResult{
				Project: &Project{ID: 1, Slug: "ntm"},
				Agent:   &Agent{ID: 5, Name: "BlueLake"},
				Inbox:   []InboxMessage{},
			}, nil
		},
	}))
	defer server.Close()

	c := NewClient(WithBaseURL(server.URL + "/"))
	result, err := c.StartSession(context.Background(), "/test", "claude-code", "opus-4.5", "testing")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if result.Project.Slug != "ntm" {
		t.Errorf("project slug = %q, want ntm", result.Project.Slug)
	}
	if result.Agent.Name != "BlueLake" {
		t.Errorf("agent name = %q, want BlueLake", result.Agent.Name)
	}
}

func TestPrepareThread(t *testing.T) {
	t.Parallel()

	server := httptest.NewServer(mockMCPHandler(t, map[string]func(args map[string]interface{}) (interface{}, *JSONRPCError){
		"macro_prepare_thread": func(args map[string]interface{}) (interface{}, *JSONRPCError) {
			// Match the server's actual macro envelope, independently of our
			// client structs: summary and examples are nested under thread.
			return map[string]interface{}{
				"project": map[string]interface{}{"id": 1, "slug": "test", "human_key": "/test"},
				"agent":   map[string]interface{}{"id": 5, "name": "BlueLake"},
				"thread": map[string]interface{}{
					"thread_id": args["thread_id"],
					"summary": map[string]interface{}{
						"participants": []string{"BlueLake"},
						"key_points":   []string{"point1"},
						"action_items": []string{"item1"},
					},
					"examples":       []map[string]interface{}{{"id": 42, "subject": "Plan"}},
					"total_messages": 7,
				},
				"inbox": []interface{}{},
			}, nil
		},
	}))
	defer server.Close()

	c := NewClient(WithBaseURL(server.URL + "/"))
	trueVal := true
	falseVal := false
	result, err := c.PrepareThread(context.Background(), PrepareThreadOptions{
		ProjectKey:         "/test",
		ThreadID:           "TKT-99",
		Program:            "claude-code",
		Model:              "opus-4.5",
		AgentName:          "BlueLake",
		TaskDescription:    "testing",
		LLMModel:           "opus-4.5",
		InboxLimit:         5,
		IncludeExamples:    &trueVal,
		IncludeInboxBodies: &falseVal,
		LLMMode:            &trueVal,
		RegisterIfMissing:  &trueVal,
	})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if result.Thread == nil || result.Thread.ThreadID != "TKT-99" {
		t.Fatalf("thread = %+v, want TKT-99", result.Thread)
	}
	if result.Thread.TotalMessages != 7 || len(result.Thread.Summary.KeyPoints) != 1 || len(result.Thread.Examples) != 1 || result.Thread.Examples[0].ID != 42 {
		t.Fatalf("macro discarded thread evidence: %+v", result.Thread)
	}
}

func TestContactHandshake(t *testing.T) {
	t.Parallel()

	server := httptest.NewServer(mockMCPHandler(t, map[string]func(args map[string]interface{}) (interface{}, *JSONRPCError){
		"macro_contact_handshake": func(args map[string]interface{}) (interface{}, *JSONRPCError) {
			return map[string]interface{}{
				"request": map[string]interface{}{
					"from_agent": "TestAgent", "to_agent": "BlueLake", "status": "pending",
					"from_project": "test", "to_project": "other",
				},
				"response": map[string]interface{}{"from": "TestAgent", "to": "BlueLake", "approved": true, "updated": 1},
				"welcome_message": map[string]interface{}{
					"count": 1,
					"deliveries": []map[string]interface{}{{
						"project": "other", "payload": map[string]interface{}{"id": 12, "subject": "Hello!"},
					}},
				},
			}, nil
		},
	}))
	defer server.Close()

	c := NewClient(WithBaseURL(server.URL + "/"))
	result, err := c.ContactHandshake(context.Background(), ContactHandshakeOptions{
		ProjectKey:      "/test",
		AgentName:       "TestAgent",
		ToAgent:         "BlueLake",
		ToProject:       "/other",
		Reason:          "coordination",
		Program:         "claude-code",
		Model:           "opus-4.5",
		TaskDescription: "testing",
		AutoAccept:      true,
		WelcomeSubject:  "Hello!",
		WelcomeBody:     "Hi there",
		TTLSeconds:      7200,
	})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if result.Request == nil || result.Request.Status != "pending" || result.Response == nil || !result.Response.Approved {
		t.Fatalf("contact request/approval was discarded: %+v", result)
	}
	if result.WelcomeMsg == nil || result.WelcomeMsg.Count != 1 || len(result.WelcomeMsg.Deliveries) != 1 || result.WelcomeMsg.Deliveries[0].Payload.ID != 12 {
		t.Fatalf("welcome delivery receipt was discarded: %+v", result.WelcomeMsg)
	}
}

func TestSendOverseerMessage(t *testing.T) {
	t.Parallel()

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !strings.Contains(r.URL.Path, "/overseer/send") {
			// Handle MCP requests normally (not used here)
			w.WriteHeader(http.StatusNotFound)
			return
		}

		var body map[string]interface{}
		json.NewDecoder(r.Body).Decode(&body)

		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(OverseerSendResult{
			Success:    true,
			MessageID:  300,
			Recipients: []string{"BlueLake"},
		})
	}))
	defer server.Close()

	c := NewClient(WithBaseURL(server.URL + "/mcp/"))
	result, err := c.SendOverseerMessage(context.Background(), OverseerMessageOptions{
		ProjectSlug: "ntm",
		Recipients:  []string{"BlueLake"},
		Subject:     "Urgent task",
		BodyMD:      "Please do this",
		ThreadID:    "thread-1",
	})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if !result.Success {
		t.Error("expected success=true")
	}
	if result.MessageID != 300 {
		t.Errorf("messageID = %d, want 300", result.MessageID)
	}
}

func TestOverseerInterventionContract(t *testing.T) {
	for _, legacy := range []bool{false, true} {
		for _, recipients := range [][]string{{"BlueLake"}, {"BlueLake", "RedStone"}} {
			t.Run(fmt.Sprintf("legacy=%v/recipients=%d", legacy, len(recipients)), func(t *testing.T) {
				var calls int
				server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					calls++
					if r.URL.Path != "/mail/project/overseer/send" || r.Header.Get("Authorization") != "Bearer operator-token" {
						t.Errorf("unexpected request: %s, authorization=%q", r.URL.Path, r.Header.Get("Authorization"))
						http.Error(w, "unauthorized", http.StatusUnauthorized)
						return
					}
					var body map[string]interface{}
					if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
						t.Error(err)
					}
					// Old HTTP servers ignore new audit fields; current servers
					// enforce these before creating the system identity.
					if !legacy && (body["intent"] != "human_overseer_send" || body["reason"] != DefaultOverseerReason ||
						body["confirm_multiple"] != (len(recipients) > 1)) {
						http.Error(w, `{"error":"invalid intervention audit fields"}`, http.StatusBadRequest)
						return
					}
					if _, ok := body["broadcast"]; ok {
						t.Error("must use explicit recipients, never broadcast")
					}
					if body["body_md"] != "operator instructions" || body["thread_id"] != "incident-355" {
						t.Errorf("message semantics changed: %v", body)
					}
					_ = json.NewEncoder(w).Encode(OverseerSendResult{Success: true, MessageID: 355, Recipients: recipients})
				}))
				defer server.Close()
				c := NewClient(WithBaseURL(server.URL+"/mcp/"), WithToken("operator-token"))
				result, err := c.SendOverseerMessage(t.Context(), OverseerMessageOptions{
					ProjectKey: "/project", ProjectSlug: "project", Recipients: recipients,
					Subject: "intervention", BodyMD: "operator instructions", ThreadID: "incident-355",
				})
				if err != nil || result.MessageID != 355 || calls != 1 {
					t.Fatalf("result=%+v, err=%v, calls=%d", result, err, calls)
				}
			})
		}
	}
}

func TestOverseerRejectionNeverFallsBack(t *testing.T) {
	for _, status := range []int{400, 401, 403, 404, 405, 500} {
		for _, key := range []string{"error", "detail"} {
			t.Run(fmt.Sprintf("%d/%s", status, key), func(t *testing.T) {
				var calls int
				server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					calls++
					w.WriteHeader(status)
					_ = json.NewEncoder(w).Encode(map[string]string{key: "operator permission denied"})
				}))
				defer server.Close()
				c := NewClient(WithBaseURL(server.URL + "/mcp/"))
				_, err := c.SendOverseerMessage(t.Context(), OverseerMessageOptions{
					ProjectKey: "/project", ProjectSlug: "project", Recipients: []string{"BlueLake"},
					Subject: "intervention", BodyMD: "instructions",
				})
				if err == nil || !strings.Contains(err.Error(), "operator permission denied") || calls != 1 {
					t.Fatalf("err=%v, calls=%d", err, calls)
				}
				if (status == 401 || status == 403) && !IsUnauthorized(err) {
					t.Errorf("authentication classification lost: %v", err)
				}
			})
		}
	}
}

func TestOverseerAmbiguousReceiptNeverRetries(t *testing.T) {
	for _, body := range []string{"not json", "null", "{}", `{"success":false,"message_id":1}`} {
		t.Run(body, func(t *testing.T) {
			var calls int
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				calls++
				_, _ = w.Write([]byte(body))
			}))
			defer server.Close()
			c := NewClient(WithBaseURL(server.URL + "/mcp/"))
			_, err := c.SendOverseerMessage(t.Context(), OverseerMessageOptions{
				ProjectKey: "/project", ProjectSlug: "project", Recipients: []string{"BlueLake"},
				Subject: "intervention", BodyMD: "instructions",
			})
			if err == nil || calls != 1 {
				t.Fatalf("ambiguous receipt must not succeed or retry: err=%v, calls=%d", err, calls)
			}
		})
	}
}

func TestOverseerStructuredRejectionNeverDowngrades(t *testing.T) {
	for _, body := range []string{
		`{"error":{"type":"FORBIDDEN","message":"human intervention disabled"}}`,
		`{"detail":[{"msg":"operator is not authorized"}]}`,
		`{"error":""}`,
	} {
		t.Run(body, func(t *testing.T) {
			var calls int
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				calls++
				w.WriteHeader(http.StatusNotFound)
				_, _ = w.Write([]byte(body))
			}))
			defer server.Close()
			c := NewClient(WithBaseURL(server.URL + "/mcp/"))
			_, err := c.SendOverseerMessage(t.Context(), OverseerMessageOptions{
				ProjectKey: "/project", ProjectSlug: "project", Recipients: []string{"BlueLake"},
				Subject: "intervention", BodyMD: "instructions",
			})
			if err == nil || IsNotImplemented(err) || calls != 1 {
				t.Fatalf("structured rejection downgraded: err=%v, calls=%d", err, calls)
			}
		})
	}
}

func TestOverseerInvalidInputDoesNotSend(t *testing.T) {
	for _, tc := range []struct {
		name   string
		change func(*OverseerMessageOptions)
	}{
		{"missing project", func(o *OverseerMessageOptions) { o.ProjectSlug = "" }},
		{"no recipients", func(o *OverseerMessageOptions) { o.Recipients = nil }},
		{"blank recipient", func(o *OverseerMessageOptions) { o.Recipients = []string{" "} }},
		{"invalid recipient Unicode", func(o *OverseerMessageOptions) { o.Recipients = []string{"\xff"} }},
		{"too many recipients", func(o *OverseerMessageOptions) {
			o.Recipients = nil
			for i := range 101 {
				o.Recipients = append(o.Recipients, fmt.Sprintf("Agent%d", i))
			}
		}},
		{"blank subject", func(o *OverseerMessageOptions) { o.Subject = " " }},
		{"long subject", func(o *OverseerMessageOptions) { o.Subject = strings.Repeat("界", 201) }},
		{"invalid subject Unicode", func(o *OverseerMessageOptions) { o.Subject = "\xff" }},
		{"blank body", func(o *OverseerMessageOptions) { o.BodyMD = " " }},
		{"long body", func(o *OverseerMessageOptions) { o.BodyMD = strings.Repeat("界", 50_001) }},
		{"invalid body Unicode", func(o *OverseerMessageOptions) { o.BodyMD = "\xff" }},
		{"blank reason", func(o *OverseerMessageOptions) { o.Reason = " " }},
		{"long reason", func(o *OverseerMessageOptions) { o.Reason = strings.Repeat("界", 501) }},
		{"invalid reason Unicode", func(o *OverseerMessageOptions) { o.Reason = "\xff" }},
		{"invalid thread Unicode", func(o *OverseerMessageOptions) { o.ThreadID = "\xff" }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				t.Error("invalid input reached server")
			}))
			defer server.Close()
			c := NewClient(WithBaseURL(server.URL + "/mcp/"))
			opts := OverseerMessageOptions{ProjectSlug: "project", Recipients: []string{"BlueLake"}, Subject: "subject", BodyMD: "body"}
			tc.change(&opts)
			if _, err := c.SendOverseerMessage(t.Context(), opts); !IsInvalidRequest(err) {
				t.Fatalf("expected invalid request, got %v", err)
			}
		})
	}
}

func TestSendOverseerMessage_Unauthorized(t *testing.T) {
	t.Parallel()

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusUnauthorized)
	}))
	defer server.Close()

	c := NewClient(WithBaseURL(server.URL + "/mcp/"))
	_, err := c.SendOverseerMessage(context.Background(), OverseerMessageOptions{
		ProjectSlug: "ntm",
		Recipients:  []string{"BlueLake"},
		Subject:     "test",
		BodyMD:      "test",
	})
	if err == nil {
		t.Fatal("expected error, got nil")
	}
	if !IsUnauthorized(err) {
		t.Errorf("expected unauthorized error, got: %v", err)
	}
}

func TestSendOverseerMessage_BadRequest(t *testing.T) {
	t.Parallel()

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusBadRequest)
		json.NewEncoder(w).Encode(map[string]string{"detail": "invalid recipients"})
	}))
	defer server.Close()

	c := NewClient(WithBaseURL(server.URL + "/mcp/"))
	_, err := c.SendOverseerMessage(context.Background(), OverseerMessageOptions{
		ProjectSlug: "ntm",
		Recipients:  []string{"UnknownAgent"},
		Subject:     "test",
		BodyMD:      "test",
	})
	if err == nil {
		t.Fatal("expected error, got nil")
	}
	if !strings.Contains(err.Error(), "invalid recipients") {
		t.Errorf("expected 'invalid recipients' in error, got: %v", err)
	}
}

func TestSendOverseerMessage_BadRequestNoDetail(t *testing.T) {
	t.Parallel()

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusBadRequest)
		w.Write([]byte("not json"))
	}))
	defer server.Close()

	c := NewClient(WithBaseURL(server.URL + "/mcp/"))
	_, err := c.SendOverseerMessage(context.Background(), OverseerMessageOptions{
		ProjectSlug: "ntm",
		Recipients:  []string{"x"},
		Subject:     "test",
		BodyMD:      "test",
	})
	if err == nil {
		t.Fatal("expected error, got nil")
	}
	if !strings.Contains(err.Error(), "bad request") {
		t.Errorf("expected 'bad request' in error, got: %v", err)
	}
}

func TestSendOverseerMessage_ServerError(t *testing.T) {
	t.Parallel()

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
	}))
	defer server.Close()

	c := NewClient(WithBaseURL(server.URL + "/mcp/"))
	_, err := c.SendOverseerMessage(context.Background(), OverseerMessageOptions{
		ProjectSlug: "ntm",
		Recipients:  []string{"x"},
		Subject:     "test",
		BodyMD:      "test",
	})
	if err == nil {
		t.Fatal("expected error, got nil")
	}
}

func TestSendOverseerMessage_Timeout(t *testing.T) {
	t.Parallel()

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		time.Sleep(200 * time.Millisecond)
	}))
	defer server.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Millisecond)
	defer cancel()

	c := NewClient(WithBaseURL(server.URL + "/mcp/"))
	_, err := c.SendOverseerMessage(ctx, OverseerMessageOptions{
		ProjectSlug: "ntm",
		Recipients:  []string{"x"},
		Subject:     "test",
		BodyMD:      "test",
	})
	if err == nil {
		t.Fatal("expected error, got nil")
	}
}

func TestInstallPrecommitGuard(t *testing.T) {
	t.Parallel()

	server := httptest.NewServer(mockMCPHandler(t, map[string]func(args map[string]interface{}) (interface{}, *JSONRPCError){
		"install_precommit_guard": func(args map[string]interface{}) (interface{}, *JSONRPCError) {
			return map[string]interface{}{"installed": true}, nil
		},
	}))
	defer server.Close()

	c := NewClient(WithBaseURL(server.URL + "/"))
	err := c.InstallPrecommitGuard(context.Background(), "/test", "/data/projects/ntm")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
}

func TestUninstallPrecommitGuard(t *testing.T) {
	t.Parallel()

	server := httptest.NewServer(mockMCPHandler(t, map[string]func(args map[string]interface{}) (interface{}, *JSONRPCError){
		"uninstall_precommit_guard": func(args map[string]interface{}) (interface{}, *JSONRPCError) {
			return map[string]interface{}{"uninstalled": true}, nil
		},
	}))
	defer server.Close()

	c := NewClient(WithBaseURL(server.URL + "/"))
	err := c.UninstallPrecommitGuard(context.Background(), "/data/projects/ntm")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
}

func TestGetMessage_NotImplemented(t *testing.T) {
	t.Parallel()

	server := httptest.NewServer(mockMCPHandler(t, map[string]func(args map[string]interface{}) (interface{}, *JSONRPCError){}))
	defer server.Close()

	c := NewClient(WithBaseURL(server.URL + "/"))
	_, err := c.GetMessage(context.Background(), "/test", 42)
	if err == nil {
		t.Fatal("expected error, got nil")
	}
	if !IsNotImplemented(err) {
		t.Fatalf("expected not-implemented error, got %v", err)
	}
}

func TestSetContactPolicy(t *testing.T) {
	t.Parallel()

	server := httptest.NewServer(mockMCPHandler(t, map[string]func(args map[string]interface{}) (interface{}, *JSONRPCError){
		"set_contact_policy": func(args map[string]interface{}) (interface{}, *JSONRPCError) {
			return ContactPolicyResult{
				AgentName: "BlueLake",
				Policy:    args["policy"].(string),
			}, nil
		},
	}))
	defer server.Close()

	c := NewClient(WithBaseURL(server.URL + "/"))
	result, err := c.SetContactPolicy(context.Background(), "/test", "BlueLake", "open")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if result == nil {
		t.Fatal("expected non-nil result")
	}
	if result.AgentName != "BlueLake" {
		t.Fatalf("agent_name = %q, want BlueLake", result.AgentName)
	}
	if result.Policy != "open" {
		t.Fatalf("policy = %q, want open", result.Policy)
	}
}

func TestCheckConflicts(t *testing.T) {
	t.Parallel()

	mustFlexTime := func(value string) FlexTime {
		t.Helper()
		parsed, err := time.Parse(time.RFC3339, value)
		if err != nil {
			t.Fatalf("parse time %q: %v", value, err)
		}
		return FlexTime{Time: parsed}
	}

	server := httptest.NewServer(mockMCPHandler(t, map[string]func(args map[string]interface{}) (interface{}, *JSONRPCError){
		"list_file_reservations": func(args map[string]interface{}) (interface{}, *JSONRPCError) {
			return []FileReservation{
				{
					ID:          1,
					PathPattern: "internal/**",
					AgentName:   "BlueLake",
					Exclusive:   true,
					CreatedTS:   mustFlexTime("2026-01-01T00:00:00Z"),
					ExpiresTS:   mustFlexTime("2099-01-01T00:00:00Z"),
				},
				{
					ID:          2,
					PathPattern: "internal/cli/*.go",
					AgentName:   "RedStone",
					Exclusive:   false,
					CreatedTS:   mustFlexTime("2026-01-01T00:00:00Z"),
					ExpiresTS:   mustFlexTime("2099-01-01T00:00:00Z"),
				},
				{
					ID:          3,
					PathPattern: "docs/**",
					AgentName:   "GreenLake",
					Exclusive:   false,
					CreatedTS:   mustFlexTime("2026-01-01T00:00:00Z"),
					ExpiresTS:   mustFlexTime("2099-01-01T00:00:00Z"),
				},
			}, nil
		},
	}))
	defer server.Close()

	c := NewClient(WithBaseURL(server.URL + "/"))
	conflicts, err := c.CheckConflicts(context.Background(), "/test", []string{"internal/cli/*.go", "docs/**"})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(conflicts) != 1 {
		t.Fatalf("len(conflicts) = %d, want 1", len(conflicts))
	}
	if conflicts[0].Path != "internal/cli/*.go" {
		t.Errorf("path = %q, want internal/cli/*.go", conflicts[0].Path)
	}
	if got := strings.Join(conflicts[0].Holders, ","); got != "BlueLake,RedStone" {
		t.Errorf("holders = %q, want BlueLake,RedStone", got)
	}
}

func TestReservationPatternsOverlapKeepsQualifiedWildcardsWithinOneDirectory(t *testing.T) {
	t.Parallel()

	if ReservationPatternsOverlap("internal/cli/subdir/file.go", "internal/cli/*.go", "") {
		t.Fatal("qualified wildcard matched a file in a nested directory")
	}
	if !ReservationPatternsOverlap("internal/cli/file.go", "internal/cli/*.go", "") {
		t.Fatal("qualified wildcard did not match a file in its directory")
	}
	if !ReservationPatternsOverlap("internal/cli/subdir/file.go", "*.go", "") {
		t.Fatal("basename wildcard did not match a nested Go file")
	}
}

func TestForceReleaseReservation(t *testing.T) {
	t.Parallel()

	server := httptest.NewServer(mockMCPHandler(t, map[string]func(args map[string]interface{}) (interface{}, *JSONRPCError){
		"force_release_file_reservation": func(args map[string]interface{}) (interface{}, *JSONRPCError) {
			return ForceReleaseResult{
				Success:        true,
				PreviousHolder: "BlueLake",
				PathPattern:    "a/*",
				Notified:       true,
			}, nil
		},
	}))
	defer server.Close()

	c := NewClient(WithBaseURL(server.URL + "/"))
	result, err := c.ForceReleaseReservation(context.Background(), ForceReleaseOptions{
		ProjectKey:     "/test",
		AgentName:      "TestAgent",
		ReservationID:  1,
		Note:           "stale lock",
		NotifyPrevious: true,
	})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if !result.Success {
		t.Error("expected success=true")
	}
	if result.PreviousHolder != "BlueLake" {
		t.Errorf("previous holder = %q, want BlueLake", result.PreviousHolder)
	}
}

func TestCallToolWithTimeout(t *testing.T) {
	t.Parallel()

	server := httptest.NewServer(mockMCPHandler(t, map[string]func(args map[string]interface{}) (interface{}, *JSONRPCError){
		"test_tool": func(args map[string]interface{}) (interface{}, *JSONRPCError) {
			return map[string]interface{}{"ok": true}, nil
		},
	}))
	defer server.Close()

	c := NewClient(WithBaseURL(server.URL + "/"))
	result, err := c.callToolWithTimeout(context.Background(), "test_tool", nil, 5*time.Second)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if !strings.Contains(string(result), "true") {
		t.Errorf("unexpected result: %s", string(result))
	}
}

func TestRenewReservations_Options(t *testing.T) {
	t.Parallel()

	server := httptest.NewServer(mockMCPHandler(t, map[string]func(args map[string]interface{}) (interface{}, *JSONRPCError){
		"renew_file_reservations": func(args map[string]interface{}) (interface{}, *JSONRPCError) {
			return RenewReservationsResult{Renewed: 1}, nil
		},
	}))
	defer server.Close()

	c := NewClient(WithBaseURL(server.URL + "/"))
	result, err := c.RenewReservations(context.Background(), RenewReservationsOptions{
		ProjectKey:    "/test",
		AgentName:     "TestAgent",
		ExtendSeconds: 900,
	})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if result.Renewed != 1 {
		t.Errorf("renewed = %d, want 1", result.Renewed)
	}
}

func TestListAgents_Alias(t *testing.T) {
	t.Parallel()

	server := httptest.NewServer(mockMCPHandler(t, map[string]func(args map[string]interface{}) (interface{}, *JSONRPCError){
		"resource:resource://agents/%2Ftest": func(args map[string]interface{}) (interface{}, *JSONRPCError) {
			return map[string]interface{}{
				"contents": []map[string]interface{}{
					{"text": `[{"id":1,"name":"BlueLake","program":"claude-code","model":"opus-4.5"}]`},
				},
			}, nil
		},
	}))
	defer server.Close()

	c := NewClient(WithBaseURL(server.URL + "/"))
	agents, err := c.ListAgents(context.Background(), "/test")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(agents) != 1 {
		t.Fatalf("len(agents) = %d, want 1", len(agents))
	}
	if agents[0].Name != "BlueLake" {
		t.Errorf("agent name = %q, want BlueLake", agents[0].Name)
	}
}

func TestRegisterAgent_WithOptionalFields(t *testing.T) {
	t.Parallel()

	var receivedArgs map[string]interface{}
	server := httptest.NewServer(mockMCPHandler(t, map[string]func(args map[string]interface{}) (interface{}, *JSONRPCError){
		"register_agent": func(args map[string]interface{}) (interface{}, *JSONRPCError) {
			receivedArgs = args
			return Agent{ID: 1, Name: "TestAgent", Program: "ntm", Model: "opus"}, nil
		},
	}))
	defer server.Close()

	c := NewClient(WithBaseURL(server.URL + "/"))
	_, err := c.RegisterAgent(context.Background(), RegisterAgentOptions{
		ProjectKey:      "/test",
		Program:         "claude-code",
		Model:           "opus-4.5",
		Name:            "TestAgent",
		TaskDescription: "testing",
	})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	// Verify optional fields were passed
	if receivedArgs["name"] != "TestAgent" {
		t.Errorf("name = %v, want TestAgent", receivedArgs["name"])
	}
	if receivedArgs["task_description"] != "testing" {
		t.Errorf("task_description = %v, want testing", receivedArgs["task_description"])
	}
}

func TestFetchInbox_WithAllOptions(t *testing.T) {
	t.Parallel()

	var receivedArgs map[string]interface{}
	server := httptest.NewServer(mockMCPHandler(t, map[string]func(args map[string]interface{}) (interface{}, *JSONRPCError){
		"fetch_inbox": func(args map[string]interface{}) (interface{}, *JSONRPCError) {
			receivedArgs = args
			return map[string]interface{}{
				"result": []InboxMessage{
					{ID: 1, Subject: "test", From: "BlueLake"},
				},
			}, nil
		},
	}))
	defer server.Close()

	c := NewClient(WithBaseURL(server.URL + "/"))
	sinceTS := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	msgs, err := c.FetchInbox(context.Background(), FetchInboxOptions{
		ProjectKey:    "/test",
		AgentName:     "TestAgent",
		UrgentOnly:    true,
		SinceTS:       &sinceTS,
		Limit:         5,
		IncludeBodies: true,
	})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(msgs) != 1 {
		t.Fatalf("len(msgs) = %d, want 1", len(msgs))
	}

	// Verify optional args were set
	if receivedArgs["mark_read"] != false {
		t.Fatalf("fetch_inbox must preserve unread state: mark_read = %v", receivedArgs["mark_read"])
	}
	if receivedArgs["urgent_only"] != true {
		t.Errorf("urgent_only = %v, want true", receivedArgs["urgent_only"])
	}
	if receivedArgs["include_bodies"] != true {
		t.Errorf("include_bodies = %v, want true", receivedArgs["include_bodies"])
	}
	if receivedArgs["limit"] == nil {
		t.Error("expected limit to be set")
	}
	if receivedArgs["since_ts"] == nil {
		t.Error("expected since_ts to be set")
	}
}

func TestFetchInboxStrictServerUsesReadOnlyResource(t *testing.T) {
	since := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	const uri = "resource://inbox/BlueLake?agent_token=local%2Btoken&format=json&include_bodies=true&limit=5&project=%2Fmy+project&since_ts=2026-01-01T00%3A00%3A00Z&urgent_only=true"
	var toolCalls, resourceReads int
	server := httptest.NewServer(mockMCPHandler(t, map[string]func(map[string]interface{}) (interface{}, *JSONRPCError){
		"fetch_inbox": func(args map[string]interface{}) (interface{}, *JSONRPCError) {
			toolCalls++
			if args["mark_read"] != false {
				t.Error("retried inbox tool without the non-consuming option")
			}
			return MCPToolResult{IsError: true, Content: []MCPContentBlock{{Type: "text", Text: "mark_read: Unexpected keyword argument"}}}, nil
		},
		"resource:" + uri: func(_ map[string]interface{}) (interface{}, *JSONRPCError) {
			resourceReads++
			return map[string]any{"contents": []map[string]string{{"text": `{"agent":"BlueLake","project":"/my project","messages":[{"id":31,"body_md":"review","read_at":null}]}`}}}, nil
		},
	}))
	defer server.Close()
	client := NewClient(WithBaseURL(server.URL + "/"))
	client.SetRegistrationToken("/my project", "BlueLake", "local+token")
	rows, err := client.FetchInbox(context.Background(), FetchInboxOptions{
		ProjectKey: "/my project", AgentName: "BlueLake", UrgentOnly: true, IncludeBodies: true, Limit: 5, SinceTS: &since,
	})
	if err != nil || len(rows) != 1 || rows[0].ID != 31 || rows[0].ReadAt != nil || rows[0].BodyMD != "review" || toolCalls != 1 || resourceReads != 1 {
		t.Fatalf("peek returned rows=%v err=%v, tool calls=%d resource reads=%d", rows, err, toolCalls, resourceReads)
	}
}

// queue-dry and commit-ready read an agent's unresolved urgent mail. Without
// the read-state filters a page of the newest urgent messages fills up with
// mail the agent already handled. FetchInbox must send them, send nothing it
// was not asked for, and fall back to the unfiltered page (a superset) when a
// server rejects them.
func TestFetchInboxSendsReadStateFilters(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name string
		opts FetchInboxOptions
		want map[string]bool
	}{
		{"none", FetchInboxOptions{UrgentOnly: true}, map[string]bool{"unread_only": false, "ack_overdue_only": false}},
		{"unread", FetchInboxOptions{UrgentOnly: true, UnreadOnly: true}, map[string]bool{"unread_only": true, "ack_overdue_only": false}},
		{"ack overdue", FetchInboxOptions{UrgentOnly: true, AckOverdueOnly: true}, map[string]bool{"unread_only": false, "ack_overdue_only": true}},
	} {
		var received map[string]interface{}
		server := httptest.NewServer(mockMCPHandler(t, map[string]func(args map[string]interface{}) (interface{}, *JSONRPCError){
			"fetch_inbox": func(args map[string]interface{}) (interface{}, *JSONRPCError) {
				received = args
				return map[string]interface{}{"result": []InboxMessage{{ID: 7}}}, nil
			},
		}))
		opts := tc.opts
		opts.ProjectKey, opts.AgentName, opts.Limit = "/test", "TestAgent", 50
		rows, err := NewClient(WithBaseURL(server.URL+"/")).FetchInbox(context.Background(), opts)
		server.Close()
		if err != nil || len(rows) != 1 {
			t.Fatalf("%s: FetchInbox rows=%v err=%v", tc.name, rows, err)
		}
		for arg, want := range tc.want {
			got, sent := received[arg]
			if sent != want || (want && got != true) {
				t.Errorf("%s: fetch_inbox %s = %v (sent %v), want sent=%v", tc.name, arg, got, sent, want)
			}
		}
	}

	var calls []map[string]interface{}
	server := httptest.NewServer(mockMCPHandler(t, map[string]func(args map[string]interface{}) (interface{}, *JSONRPCError){
		"fetch_inbox": func(args map[string]interface{}) (interface{}, *JSONRPCError) {
			calls = append(calls, args)
			if _, ok := args["unread_only"]; ok {
				return MCPToolResult{IsError: true, Content: []MCPContentBlock{{Type: "text", Text: "unread_only: Unexpected keyword argument"}}}, nil
			}
			return map[string]interface{}{"result": []InboxMessage{{ID: 8}}}, nil
		},
	}))
	defer server.Close()
	rows, err := NewClient(WithBaseURL(server.URL+"/")).FetchInbox(context.Background(), FetchInboxOptions{
		ProjectKey: "/test", AgentName: "TestAgent", UrgentOnly: true, UnreadOnly: true, Limit: 50,
	})
	if err != nil || len(rows) != 1 || rows[0].ID != 8 || len(calls) != 2 {
		t.Fatalf("server without unread_only: rows=%v err=%v calls=%d, want the unfiltered page on a retry", rows, err, len(calls))
	}
	if _, sent := calls[1]["unread_only"]; sent || calls[1]["urgent_only"] != true || calls[1]["mark_read"] != false {
		t.Fatalf("retry args = %v, want urgent_only and mark_read=false kept, unread_only dropped", calls[1])
	}
}

// resourceOnlyInboxServer is pythonInboxServer answering its views with an
// error, as when a view read fails: the client's fallback path.
func resourceOnlyInboxServer(t *testing.T, project, agent string, inbox []map[string]any, stall ...func(limit int) bool) (*httptest.Server, func() []int) {
	t.Helper()
	server, limits, _ := pythonInboxServer(t, project, agent, inbox, false, stall...)
	return server, limits
}

// pythonInboxServer stands in for the Python Agent Mail server
// (mcp_agent_mail app.py): fetch_inbox rejects mark_read, and
// resource://inbox/{agent} answers the newest messages (urgent_only,
// since_ts, limit defaulting to 20 and clamped to 1000) in any read state,
// with read_at but no acknowledgement field. A message's "ack_ts" key marks
// it acknowledged; no inbox row shows it. It records each inbox read's limit.
// An inbox read whose limit stall reports true answers only when its request
// is abandoned, as the Python server's per-message git enrichment outlasts a
// short deadline on a large page.
//
// With views set it also answers, as one query without enrichment,
// resource://views/urgent-unread/{agent} (urgent_unread_view: urgent or
// high, read_at null, newest first, limit) and
// resource://views/ack-required/{agent} (ack_required_view: ack_required and
// no ack_ts, newest first, limit; message fields only, so neither read_at
// nor from). Without views a view read is a JSON-RPC error. The third result
// lists the view URIs read.
func pythonInboxServer(t *testing.T, project, agent string, inbox []map[string]any, views bool, stall ...func(limit int) bool) (*httptest.Server, func() []int, func() []string) {
	t.Helper()
	var mu sync.Mutex
	var limits []int
	var viewReads []string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req JSONRPCRequest
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			t.Errorf("decode request: %v", err)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		params, _ := req.Params.(map[string]interface{})
		reply := func(result any) {
			raw, _ := json.Marshal(result)
			_ = json.NewEncoder(w).Encode(JSONRPCResponse{JSONRPC: "2.0", ID: req.ID, Result: raw})
		}
		switch req.Method {
		case "tools/call":
			if params["name"] != "fetch_inbox" {
				t.Errorf("unexpected tool %v", params["name"])
			}
			reply(MCPToolResult{IsError: true, Content: []MCPContentBlock{{Type: "text", Text: "mark_read: Unexpected keyword argument"}}})
		case "resources/read":
			uri, _ := params["uri"].(string)
			u, err := url.Parse(uri)
			resource := u.Host + strings.TrimSuffix(u.Path, "/"+agent)
			if err != nil || !strings.HasSuffix(u.Path, "/"+agent) || u.Query().Get("project") != project || u.Query().Get("format") != "json" {
				t.Errorf("unexpected resource %q", uri)
			}
			q := u.Query()
			limit := 20
			if v := q.Get("limit"); v != "" {
				limit, _ = strconv.Atoi(v)
			}
			limit = min(limit, 1000)
			// row is msg as _list_inbox (app.py) reports it: no
			// acknowledgement.
			row := func(msg map[string]any) map[string]any {
				out := maps.Clone(msg)
				delete(out, "ack_ts")
				return out
			}
			messages := make([]map[string]any, 0, limit)
			switch resource {
			case "inbox":
				mu.Lock()
				limits = append(limits, limit)
				mu.Unlock()
				for _, stalls := range stall {
					if stalls(limit) {
						<-r.Context().Done()
						return
					}
				}
				var since time.Time
				if v := q.Get("since_ts"); v != "" {
					since, _ = time.Parse(time.RFC3339, v)
				}
				for _, msg := range inbox { // newest first
					created, _ := time.Parse(time.RFC3339, msg["created_ts"].(string))
					if q.Get("urgent_only") == "true" && msg["importance"] != "urgent" && msg["importance"] != "high" {
						continue
					}
					if !since.IsZero() && !created.After(since) {
						continue
					}
					if len(messages) == limit {
						break
					}
					messages = append(messages, row(msg))
				}
			case "views/urgent-unread", "views/ack-required":
				mu.Lock()
				viewReads = append(viewReads, uri)
				mu.Unlock()
				if !views {
					_ = json.NewEncoder(w).Encode(JSONRPCResponse{JSONRPC: "2.0", ID: req.ID,
						Error: &JSONRPCError{Code: -32002, Message: "Unknown resource: " + uri}})
					return
				}
				for _, msg := range inbox { // newest first
					if len(messages) == limit {
						break
					}
					if resource == "views/urgent-unread" {
						if (msg["importance"] == "urgent" || msg["importance"] == "high") && msg["read_at"] == nil {
							messages = append(messages, row(msg))
						}
						continue
					}
					if msg["ack_required"] == true && msg["ack_ts"] == nil {
						// _message_to_dict plus kind: no read_at or from.
						messages = append(messages, map[string]any{"id": msg["id"], "subject": msg["subject"], "importance": msg["importance"],
							"ack_required": true, "created_ts": msg["created_ts"], "sender_id": 7, "kind": "to"})
					}
				}
			default:
				t.Errorf("unexpected resource %q", uri)
			}
			text, _ := json.Marshal(map[string]any{"project": project, "agent": agent, "count": len(messages), "messages": messages})
			reply(map[string]any{"contents": []map[string]string{{"text": string(text)}}})
		default:
			t.Errorf("unexpected method %q", req.Method)
		}
	}))
	t.Cleanup(server.Close)
	return server, func() []int {
			mu.Lock()
			defer mu.Unlock()
			return append([]int(nil), limits...)
		}, func() []string {
			mu.Lock()
			defer mu.Unlock()
			return append([]string(nil), viewReads...)
		}
}

// resourceOnlyInbox builds an inbox, newest first: read messages, then
// unread ones, each a minute older than the one before.
func resourceOnlyInbox(now time.Time, read, unread int, importance string, ackRequired bool) []map[string]any {
	inbox := make([]map[string]any, 0, read+unread)
	for i := range read + unread {
		created := now.Add(-time.Duration(i+1) * time.Minute)
		msg := map[string]any{"id": i + 1, "subject": "status", "importance": importance, "ack_required": ackRequired,
			"created_ts": created.Format(time.RFC3339), "read_at": nil}
		if i < read {
			msg["read_at"] = created.Add(30 * time.Second).Format(time.RFC3339)
		}
		inbox = append(inbox, msg)
	}
	return inbox
}

// bd-f5ht1: on a server whose inbox resource ignores read state, every
// read-state filtered page was the newest page, so an agent that had read 50
// urgent messages read as a full page of unread mail, and commit-ready
// blocked on inbox_truncated. FetchInbox must find the older unread mail,
// return only it, and read the page as complete.
func TestFetchInboxReadStateFiltersOnResourceOnlyServer(t *testing.T) {
	t.Parallel()
	now := time.Now().UTC()
	server, limits := resourceOnlyInboxServer(t, "/proj", "BlueLake", resourceOnlyInbox(now, 60, 3, "urgent", false))
	client := NewClient(WithBaseURL(server.URL + "/"))
	opts := FetchInboxOptions{ProjectKey: "/proj", AgentName: "BlueLake", UrgentOnly: true, UnreadOnly: true, Limit: 50}

	rows, err := client.FetchInbox(context.Background(), opts)
	if err != nil {
		t.Fatalf("FetchInbox: %v", err)
	}
	var ids []int
	for _, row := range rows {
		ids = append(ids, row.ID)
	}
	if fmt.Sprint(ids) != "[61 62 63]" {
		t.Fatalf("unread page = %v, want only the three older unread messages [61 62 63]", ids)
	}

	page, err := client.FetchInboxPage(context.Background(), opts)
	if err != nil {
		t.Fatalf("FetchInboxPage: %v", err)
	}
	if page.Truncated || page.ScanCapReached || !page.LocallyFiltered || page.Scanned != 63 || len(page.Messages) != 3 {
		t.Fatalf("page = %+v, want a complete locally filtered page of 3 from 63 scanned", page)
	}
	// Each fetch reads the requested page, then widens to the server cap.
	if got := fmt.Sprint(limits()); got != "[50 1000 50 1000]" {
		t.Fatalf("resource limits = %s, want [50 1000 50 1000]", got)
	}

	// A full page of matches is a truncation on any server.
	full, _ := resourceOnlyInboxServer(t, "/proj", "BlueLake", resourceOnlyInbox(now, 5, 70, "urgent", false))
	page, err = NewClient(WithBaseURL(full.URL+"/")).FetchInboxPage(context.Background(), opts)
	if err != nil || !page.Truncated || page.ScanCapReached || len(page.Messages) != 50 || page.Messages[0].ID != 6 {
		t.Fatalf("70 unread behind 5 read: page=%+v err=%v, want the newest 50 unread and Truncated", page, err)
	}
}

// When the scan reaches the server's 1000-message cap without filling the
// page, older matching mail cannot be ruled out: FetchInboxPage says why, and
// FetchInbox refuses to present the short page as the whole answer.
func TestFetchInboxResourceOnlyScanCapIsATruncation(t *testing.T) {
	t.Parallel()
	now := time.Now().UTC()
	server, _ := resourceOnlyInboxServer(t, "/proj", "BlueLake", resourceOnlyInbox(now, InboxScanLimit, 2, "urgent", false))
	client := NewClient(WithBaseURL(server.URL + "/"))
	opts := FetchInboxOptions{ProjectKey: "/proj", AgentName: "BlueLake", UrgentOnly: true, UnreadOnly: true, Limit: 50}
	page, err := client.FetchInboxPage(context.Background(), opts)
	if err != nil || !page.Truncated || !page.ScanCapReached || !page.LocallyFiltered || page.Scanned != InboxScanLimit || len(page.Messages) != 0 {
		t.Fatalf("1000 read messages ahead of 2 unread: page=%+v err=%v, want ScanCapReached with no proven matches", page, err)
	}
	if rows, err := client.FetchInbox(context.Background(), opts); err == nil || !strings.Contains(err.Error(), "cannot filter by read state") {
		t.Fatalf("FetchInbox = %v, %v; an unproven short page must be an error naming the cause", rows, err)
	}
}

// ack_overdue_only keeps unacknowledged ack-required mail older than 30
// minutes. The resource reports no acknowledgements, so every ack-required
// message is pending; only its age can exclude it.
func TestFetchInboxAckOverdueOnResourceOnlyServer(t *testing.T) {
	t.Parallel()
	now := time.Now().UTC()
	inbox := resourceOnlyInbox(now, 0, 4, "urgent", true)
	inbox[0]["created_ts"] = now.Add(-5 * time.Minute).Format(time.RFC3339) // not yet overdue
	inbox[1]["ack_required"] = false
	inbox[2]["created_ts"] = now.Add(-2 * time.Hour).Format(time.RFC3339)
	inbox[3]["created_ts"] = now.Add(-3 * time.Hour).Format(time.RFC3339)
	server, _ := resourceOnlyInboxServer(t, "/proj", "BlueLake", inbox)
	page, err := NewClient(WithBaseURL(server.URL+"/")).FetchInboxPage(context.Background(), FetchInboxOptions{
		ProjectKey: "/proj", AgentName: "BlueLake", UrgentOnly: true, AckOverdueOnly: true, Limit: 50,
	})
	if err != nil || page.Truncated || len(page.Messages) != 2 || page.Messages[0].ID != 3 || page.Messages[1].ID != 4 {
		t.Fatalf("page=%+v err=%v, want the two overdue ack-required messages 3 and 4", page, err)
	}
}

// S2-F4: the Python server enriches each inbox message with git lookups, so
// the 1000-message scan can outlast commit-ready's per-fetch deadline. That
// made the whole fetch an error ("could not be verified"). What the first
// page showed is returned instead, marked truncated by the deadline, and
// FetchInbox still refuses to present the short page as the whole answer.
func TestFetchInboxPageScanDeadlineReturnsWhatWasRead(t *testing.T) {
	t.Parallel()
	now := time.Now().UTC()
	inbox := resourceOnlyInbox(now, 48, 15, "urgent", false) // 2 unread among the newest 50
	server, limits := resourceOnlyInboxServer(t, "/proj", "BlueLake", inbox, func(limit int) bool { return limit == InboxScanLimit })
	client := NewClient(WithBaseURL(server.URL + "/"))
	opts := FetchInboxOptions{ProjectKey: "/proj", AgentName: "BlueLake", UrgentOnly: true, UnreadOnly: true, Limit: 50}

	ctx, cancel := context.WithTimeout(context.Background(), 500*time.Millisecond)
	defer cancel()
	page, err := client.FetchInboxPage(ctx, opts)
	if err != nil {
		t.Fatalf("FetchInboxPage = %v; a scan cut short by the deadline must return what was read", err)
	}
	if !page.Truncated || !page.ScanTimedOut || page.ScanCapReached || !page.LocallyFiltered || page.Scanned != 50 ||
		len(page.Messages) != 2 || page.Messages[0].ID != 49 || page.Messages[1].ID != 50 {
		t.Fatalf("page = %+v, want the 2 unread of the first 50 read, truncated by the deadline", page)
	}
	if got := fmt.Sprint(limits()); got != "[50 1000]" {
		t.Fatalf("resource limits = %s, want the page then the scan", got)
	}

	ctx2, cancel2 := context.WithTimeout(context.Background(), 500*time.Millisecond)
	defer cancel2()
	if rows, err := client.FetchInbox(ctx2, opts); err == nil || !strings.Contains(err.Error(), "did not finish") {
		t.Fatalf("FetchInbox = %v, %v; a short page cut by the deadline must be an error naming the cause", rows, err)
	}
}

// The Python server's inbox resource reports read_at but no acknowledgement.
// Counting every read ack-required message as unacknowledged made
// commit-ready block forever on mail already acknowledged. Where its
// ack-required view cannot be read (this server answers it with an error):
// acknowledging marks a message read there, so an unread one is pending and
// a read one is set aside as unknown; a server that reports acknowledgements
// is unchanged.
func TestFetchInboxPageAckStateOnResourceOnlyServer(t *testing.T) {
	t.Parallel()
	now := time.Now().UTC()
	inbox := resourceOnlyInbox(now, 2, 2, "urgent", true)
	for _, msg := range inbox {
		msg["created_ts"] = now.Add(-2 * time.Hour).Format(time.RFC3339) // all overdue
	}
	server, _ := resourceOnlyInboxServer(t, "/proj", "BlueLake", inbox)
	client := NewClient(WithBaseURL(server.URL + "/"))
	page, err := client.FetchInboxPage(context.Background(), FetchInboxOptions{
		ProjectKey: "/proj", AgentName: "BlueLake", UrgentOnly: true, AckOverdueOnly: true, Limit: 50,
	})
	if err != nil {
		t.Fatal(err)
	}
	if !page.AckStateUnavailable || page.Truncated || len(page.Messages) != 2 || page.Messages[0].ID != 3 || page.Messages[1].ID != 4 ||
		fmt.Sprint(page.AckStateUnknownIDs) != "[1 2]" {
		t.Fatalf("page = %+v, want unread 3 and 4 pending and read 1 and 2 of unknown acknowledgement", page)
	}
	all, err := client.FetchInboxPage(context.Background(), FetchInboxOptions{ProjectKey: "/proj", AgentName: "BlueLake", UrgentOnly: true, Limit: 50})
	if err != nil || !all.AckStateUnavailable || len(all.Messages) != 4 {
		t.Fatalf("unfiltered page = %+v, %v; want all 4 rows with the acknowledgement state marked unavailable", all, err)
	}
	if !all.Messages[0].AckStateUnknown() || all.Messages[3].AckStateUnknown() || !all.Messages[3].PendingAck() {
		t.Fatalf("AckStateUnknown: read %+v must be unknown, unread %+v pending", all.Messages[0], all.Messages[3])
	}

	// The Rust server reports acknowledgements and filters itself.
	rust := httptest.NewServer(mockMCPHandler(t, map[string]func(map[string]interface{}) (interface{}, *JSONRPCError){
		"fetch_inbox": func(map[string]interface{}) (interface{}, *JSONRPCError) {
			return []map[string]any{{"id": 7, "importance": "urgent", "ack_required": true, "read_ts": now.Format(time.RFC3339)}}, nil
		},
	}))
	defer rust.Close()
	rustPage, err := NewClient(WithBaseURL(rust.URL)).FetchInboxPage(context.Background(), FetchInboxOptions{
		ProjectKey: "/proj", AgentName: "BlueLake", UrgentOnly: true, AckOverdueOnly: true, Limit: 50,
	})
	if err != nil || rustPage.AckStateUnavailable || len(rustPage.Messages) != 1 || rustPage.Messages[0].AckStateUnknown() ||
		!rustPage.Messages[0].PendingAck() {
		t.Fatalf("Rust page = %+v, %v; a server that reports acknowledgements keeps its pending ack", rustPage, err)
	}
}

// bd-qwihy: the Python server reports acknowledgements through
// resource://views/ack-required/{agent} (app.py ack_required_view: the
// agent's ack-required messages with ack_ts NULL). Read after the inbox rows,
// it says which read ack-required messages are still pending and which were
// acknowledged, so neither is reported as unknown.
func TestFetchInboxPageReadsAckStateFromPythonAckRequiredView(t *testing.T) {
	t.Parallel()
	now := time.Now().UTC()
	inbox := resourceOnlyInbox(now, 4, 1, "urgent", true)
	for _, msg := range inbox {
		msg["created_ts"] = now.Add(-2 * time.Hour).Add(-time.Duration(msg["id"].(int)) * time.Minute).Format(time.RFC3339)
	}
	inbox[0]["ack_ts"] = now.Format(time.RFC3339) // read and acknowledged
	inbox[2]["ack_ts"] = now.Format(time.RFC3339) // read and acknowledged
	// 2 and 4 are read and pending; 5 is unread and pending.
	server, _, viewReads := pythonInboxServer(t, "/proj", "BlueLake", inbox, true)
	client := NewClient(WithBaseURL(server.URL + "/"))

	page, err := client.FetchInboxPage(context.Background(), FetchInboxOptions{
		ProjectKey: "/proj", AgentName: "BlueLake", UrgentOnly: true, AckOverdueOnly: true, Limit: 50,
	})
	if err != nil {
		t.Fatal(err)
	}
	var ids []int
	for _, msg := range page.Messages {
		ids = append(ids, msg.ID)
	}
	if page.AckStateUnavailable || len(page.AckStateUnknownIDs) != 0 || page.Truncated || fmt.Sprint(ids) != "[2 4 5]" {
		t.Fatalf("overdue page = %+v, want the pending 2, 4 and 5 with every acknowledgement known", page)
	}

	all, err := client.FetchInboxPage(context.Background(), FetchInboxOptions{ProjectKey: "/proj", AgentName: "BlueLake", UrgentOnly: true, Limit: 50})
	if err != nil || all.AckStateUnavailable || len(all.Messages) != 5 {
		t.Fatalf("unfiltered page = %+v, %v; want all 5 rows with known acknowledgements", all, err)
	}
	for _, msg := range all.Messages {
		wantPending := msg.ID == 2 || msg.ID == 4 || msg.ID == 5
		if msg.AckStateUnknown() || msg.PendingAck() != wantPending {
			t.Errorf("message %d: pending=%v unknown=%v, want pending=%v", msg.ID, msg.PendingAck(), msg.AckStateUnknown(), wantPending)
		}
	}
	for _, uri := range viewReads() {
		u, _ := url.Parse(uri)
		if u.Host+u.Path != "views/ack-required/BlueLake" || u.Query().Get("limit") != "1000" {
			t.Errorf("view read %q, want the ack-required view of BlueLake at the 1000 cap", uri)
		}
	}
	if len(viewReads()) != 2 {
		t.Errorf("view reads %q, want one per page", viewReads())
	}
}

// The ack-required view lists at most InboxScanLimit messages, newest first.
// A full one speaks only for messages newer than the oldest it lists.
func TestAckRequiredViewStateNeedsTheViewToReachTheMessage(t *testing.T) {
	t.Parallel()
	at := func(minutes int) FlexTime { return FlexTime{Time: time.Date(2026, 12, 1, 12, minutes, 0, 0, time.UTC)} }
	full := &ackRequiredView{rows: []InboxMessage{{ID: 9, CreatedTS: at(30)}, {ID: 8, CreatedTS: at(20)}}, pending: map[int]bool{9: true, 8: true}}
	complete := &ackRequiredView{rows: full.rows, pending: full.pending, complete: true}
	for _, tc := range []struct {
		name string
		view *ackRequiredView
		msg  InboxMessage
		want ackState
	}{
		{"listed", full, InboxMessage{ID: 8, CreatedTS: at(20)}, ackReported},
		{"newer than the oldest listed, absent", full, InboxMessage{ID: 7, CreatedTS: at(25)}, ackConfirmed},
		{"as old as the oldest listed, absent", full, InboxMessage{ID: 6, CreatedTS: at(20)}, ackUnknown},
		{"older, absent", full, InboxMessage{ID: 5, CreatedTS: at(10)}, ackUnknown},
		{"no creation time", full, InboxMessage{ID: 4}, ackUnknown},
		{"complete view, absent", complete, InboxMessage{ID: 5, CreatedTS: at(10)}, ackConfirmed},
		{"no view", nil, InboxMessage{ID: 8, CreatedTS: at(20)}, ackUnknown},
	} {
		if got := tc.view.state(tc.msg); got != tc.want {
			t.Errorf("%s: state = %d, want %d", tc.name, got, tc.want)
		}
	}
}

// bd-qwihy: an agent with 50 or more urgent messages made commit-ready's
// unread and overdue fetches scan the Python server's newest 1000 inbox
// messages, each enriched with git lookups, and the scan outlasted its 2s
// budget: inbox_truncated on every run. The Python server's views answer
// both questions in one query each, so the scan is not read at all (here it
// would never answer) and the pages are complete.
func TestFetchInboxBusyAgentOnPythonServerReadsViewsNotTheScan(t *testing.T) {
	t.Parallel()
	now := time.Now().UTC()
	// 60 read urgent ack-required messages (40 acknowledged, 20 not, all
	// overdue), then 2 older unread ones.
	inbox := resourceOnlyInbox(now, 60, 2, "urgent", true)
	for i, msg := range inbox {
		msg["created_ts"] = now.Add(-time.Hour - time.Duration(i)*time.Minute).Format(time.RFC3339)
		if i < 60 && i%3 != 0 {
			msg["ack_ts"] = now.Format(time.RFC3339)
		}
	}
	server, limits, _ := pythonInboxServer(t, "/proj", "BlueLake", inbox, true, func(limit int) bool { return limit == InboxScanLimit })
	client := NewClient(WithBaseURL(server.URL + "/"))
	fetch := func(opts FetchInboxOptions) *InboxPage {
		t.Helper()
		opts.ProjectKey, opts.AgentName, opts.UrgentOnly, opts.Limit = "/proj", "BlueLake", true, 50
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		page, err := client.FetchInboxPage(ctx, opts)
		if err != nil {
			t.Fatalf("FetchInboxPage(%+v): %v", opts, err)
		}
		return page
	}

	unread := fetch(FetchInboxOptions{UnreadOnly: true})
	if unread.Truncated || unread.ScanTimedOut || len(unread.Messages) != 2 || unread.Messages[0].ID != 61 || unread.Messages[1].ID != 62 ||
		!unread.Messages[0].PendingAck() {
		t.Fatalf("unread page = %+v, want the 2 older unread messages, pending, complete", unread)
	}
	overdue := fetch(FetchInboxOptions{AckOverdueOnly: true})
	var ids []int
	for _, msg := range overdue.Messages {
		ids = append(ids, msg.ID)
	}
	if overdue.Truncated || overdue.ScanTimedOut || overdue.AckStateUnavailable ||
		fmt.Sprint(ids) != "[1 4 7 10 13 16 19 22 25 28 31 34 37 40 43 46 49 52 55 58 61 62]" {
		t.Fatalf("overdue page = %+v (ids %v), want the 20 read and 2 unread unacknowledged messages, complete", overdue, ids)
	}
	if overdue.Messages[0].ReadAt == nil {
		t.Fatalf("message 1 is on the first page; its read_at must come from the inbox row: %+v", overdue.Messages[0])
	}
	if got := fmt.Sprint(limits()); got != "[50 50]" {
		t.Fatalf("inbox reads = %s, want one 50-message page per fetch and no 1000-message scan", got)
	}
}

func TestCallTool_ServerDown(t *testing.T) {
	t.Parallel()

	c := NewClient(WithBaseURL("http://localhost:1/"))
	_, err := c.callTool(context.Background(), "test_tool", nil)
	if err == nil {
		t.Fatal("expected error, got nil")
	}
	if !IsServerUnavailable(err) {
		t.Errorf("expected server unavailable error, got: %v", err)
	}
}

func TestCallTool_ContextTimeout(t *testing.T) {
	t.Parallel()

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		time.Sleep(200 * time.Millisecond)
	}))
	defer server.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Millisecond)
	defer cancel()

	c := NewClient(WithBaseURL(server.URL + "/"))
	_, err := c.callTool(ctx, "test_tool", nil)
	if err == nil {
		t.Fatal("expected error, got nil")
	}
	if !IsTimeout(err) {
		t.Errorf("expected timeout error, got: %v", err)
	}
}

func TestCallTool_Non200Status(t *testing.T) {
	t.Parallel()

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
		w.Write([]byte("error"))
	}))
	defer server.Close()

	c := NewClient(WithBaseURL(server.URL + "/"))
	_, err := c.callTool(context.Background(), "test_tool", nil)
	if err == nil {
		t.Fatal("expected error, got nil")
	}
}

func TestCallTool_InvalidJSON(t *testing.T) {
	t.Parallel()

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.Write([]byte("not json"))
	}))
	defer server.Close()

	c := NewClient(WithBaseURL(server.URL + "/"))
	_, err := c.callTool(context.Background(), "test_tool", nil)
	if err == nil {
		t.Fatal("expected error for invalid JSON response")
	}
}

func TestCallTool_WithBearerToken(t *testing.T) {
	t.Parallel()

	var receivedAuth string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		receivedAuth = r.Header.Get("Authorization")
		resp := JSONRPCResponse{
			JSONRPC: "2.0",
			ID:      1,
			Result:  json.RawMessage(`{"ok":true}`),
		}
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(resp)
	}))
	defer server.Close()

	c := NewClient(WithBaseURL(server.URL+"/"), WithToken("my-secret"))
	_, err := c.callTool(context.Background(), "test", nil)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if receivedAuth != "Bearer my-secret" {
		t.Errorf("auth = %q, want 'Bearer my-secret'", receivedAuth)
	}
}

func TestReadResource_Errors(t *testing.T) {
	t.Parallel()

	t.Run("unauthorized", func(t *testing.T) {
		t.Parallel()
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusUnauthorized)
		}))
		defer server.Close()

		c := NewClient(WithBaseURL(server.URL + "/"))
		_, err := c.ReadResource(context.Background(), "resource://agents/test")
		if err == nil {
			t.Fatal("expected error, got nil")
		}
		if !IsUnauthorized(err) {
			t.Errorf("expected unauthorized, got: %v", err)
		}
	})

	t.Run("server_error", func(t *testing.T) {
		t.Parallel()
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusInternalServerError)
			w.Write([]byte("error"))
		}))
		defer server.Close()

		c := NewClient(WithBaseURL(server.URL + "/"))
		_, err := c.ReadResource(context.Background(), "resource://agents/test")
		if err == nil {
			t.Fatal("expected error, got nil")
		}
	})

	t.Run("timeout", func(t *testing.T) {
		t.Parallel()
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			time.Sleep(200 * time.Millisecond)
		}))
		defer server.Close()

		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Millisecond)
		defer cancel()

		c := NewClient(WithBaseURL(server.URL + "/"))
		_, err := c.ReadResource(ctx, "resource://agents/test")
		if err == nil {
			t.Fatal("expected error, got nil")
		}
		if !IsTimeout(err) {
			t.Errorf("expected timeout, got: %v", err)
		}
	})

	t.Run("json_rpc_error", func(t *testing.T) {
		t.Parallel()
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			resp := JSONRPCResponse{
				JSONRPC: "2.0",
				ID:      1,
				Error:   &JSONRPCError{Code: -32000, Message: "resource unavailable"},
			}
			w.Header().Set("Content-Type", "application/json")
			json.NewEncoder(w).Encode(resp)
		}))
		defer server.Close()

		c := NewClient(WithBaseURL(server.URL + "/"))
		_, err := c.ReadResource(context.Background(), "resource://agents/test")
		if err == nil {
			t.Fatal("expected error, got nil")
		}
	})
}

func TestNewClient_EnvVars(t *testing.T) {
	// Test env var fallback for base URL
	t.Setenv("AGENT_MAIL_URL", "http://envhost:9999/mcp/")
	t.Setenv("AGENT_MAIL_TOKEN", "env-token")

	c := NewClient()
	if c.baseURL != "http://envhost:9999/mcp/" {
		t.Errorf("baseURL = %q, want http://envhost:9999/mcp/", c.baseURL)
	}
	if c.bearerToken != "env-token" {
		t.Errorf("bearerToken = %q, want env-token", c.bearerToken)
	}
}

func TestNewClient_EnvURLNoTrailingSlash(t *testing.T) {
	t.Setenv("AGENT_MAIL_URL", "http://envhost:9999/mcp")
	t.Setenv("AGENT_MAIL_TOKEN", "")

	c := NewClient()
	if c.baseURL != "http://envhost:9999/mcp/" {
		t.Errorf("baseURL = %q, want http://envhost:9999/mcp/", c.baseURL)
	}
}

// TestRegistrationCarriesBarePaneBinding: a bare %N pane id in
// RegisterAgentOptions reaches the server as the pane_id tool argument (the
// contract that makes the server write its pane-binding generation receipt),
// on both registration surfaces.
func TestRegistrationCarriesBarePaneBinding(t *testing.T) {
	t.Parallel()

	var mu sync.Mutex
	seen := map[string]interface{}{}
	record := func(tool string) func(map[string]interface{}) (interface{}, *JSONRPCError) {
		return func(args map[string]interface{}) (interface{}, *JSONRPCError) {
			mu.Lock()
			seen[tool] = args["pane_id"]
			mu.Unlock()
			return Agent{ID: 1, Name: "BlueLake", Program: "ntm", Model: "opus"}, nil
		}
	}
	server := httptest.NewServer(mockMCPHandler(t, map[string]func(map[string]interface{}) (interface{}, *JSONRPCError){
		"register_agent":        record("register_agent"),
		"create_agent_identity": record("create_agent_identity"),
	}))
	defer server.Close()

	c := NewClient(WithBaseURL(server.URL + "/"))
	if _, err := c.CreateAgentIdentity(context.Background(), RegisterAgentOptions{
		ProjectKey: "/test", Program: "ntm", Model: "opus", PaneID: "%42",
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := c.RegisterAgent(context.Background(), RegisterAgentOptions{
		ProjectKey: "/test", Program: "ntm", Model: "opus", Name: "BlueLake", PaneID: "%7",
	}); err != nil {
		t.Fatal(err)
	}

	mu.Lock()
	defer mu.Unlock()
	if seen["create_agent_identity"] != "%42" {
		t.Errorf("create_agent_identity pane_id = %v, want %%42", seen["create_agent_identity"])
	}
	if seen["register_agent"] != "%7" {
		t.Errorf("register_agent pane_id = %v, want %%7", seen["register_agent"])
	}
}

// TestRegistrationOmitsNonBarePaneBinding: composite labels and empty ids are
// omitted — the registration itself still succeeds, it just carries no
// pane binding for the server to receipt.
func TestRegistrationOmitsNonBarePaneBinding(t *testing.T) {
	t.Parallel()

	for _, paneID := range []string{"", "main:0:2", "%x"} {
		var mu sync.Mutex
		var got interface{} = "sentinel-not-set"
		server := httptest.NewServer(mockMCPHandler(t, map[string]func(map[string]interface{}) (interface{}, *JSONRPCError){
			"create_agent_identity": func(args map[string]interface{}) (interface{}, *JSONRPCError) {
				mu.Lock()
				_, got = args["pane_id"], args["pane_id"]
				mu.Unlock()
				return Agent{ID: 1, Name: "BlueLake", Program: "ntm", Model: "opus"}, nil
			},
		}))
		c := NewClient(WithBaseURL(server.URL + "/"))
		_, err := c.CreateAgentIdentity(context.Background(), RegisterAgentOptions{
			ProjectKey: "/test", Program: "ntm", Model: "opus", PaneID: paneID,
		})
		server.Close()
		if err != nil {
			t.Fatalf("paneID %q: registration must still succeed: %v", paneID, err)
		}
		mu.Lock()
		if got != nil {
			t.Errorf("paneID %q: pane_id argument = %v, want absent", paneID, got)
		}
		mu.Unlock()
	}
}

// GH #333: the Python Agent Mail server has no pane-binding contract and
// rejects the whole registration over pane_id ("Unexpected keyword
// argument"). Registration retries once without the optional binding.
func TestCreateAgentIdentityRetriesWithoutUnsupportedPaneBinding(t *testing.T) {
	t.Parallel()

	var mu sync.Mutex
	var calls []map[string]interface{}
	server := httptest.NewServer(mockMCPHandler(t, map[string]func(args map[string]interface{}) (interface{}, *JSONRPCError){
		"create_agent_identity": func(args map[string]interface{}) (interface{}, *JSONRPCError) {
			mu.Lock()
			calls = append(calls, args)
			mu.Unlock()
			if _, ok := args["pane_id"]; ok {
				return MCPToolResult{IsError: true, Content: []MCPContentBlock{{Type: "text", Text: "1 validation error for call[create_agent_identity]\npane_id\n  Unexpected keyword argument [type=unexpected_keyword_argument, input_value='%1', input_type=str]"}}}, nil
			}
			return Agent{Name: "SwiftBarn", Program: "opencode", Model: "opencode/big-pickle"}, nil
		},
	}))
	defer server.Close()

	c := NewClient(WithBaseURL(server.URL + "/"))
	agent, err := c.CreateAgentIdentity(context.Background(), RegisterAgentOptions{
		ProjectKey: "/data/projects/proj", Program: "opencode", Model: "opencode/big-pickle", PaneID: "%1",
	})
	if err != nil {
		t.Fatalf("CreateAgentIdentity: %v", err)
	}
	if agent.Name != "SwiftBarn" {
		t.Fatalf("agent = %+v", agent)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(calls) != 2 {
		t.Fatalf("registration calls = %d, want the bound call and one retry", len(calls))
	}
	if calls[0]["pane_id"] != "%1" {
		t.Fatalf("first call did not carry the pane binding: %+v", calls[0])
	}
	if _, ok := calls[1]["pane_id"]; ok {
		t.Fatalf("retry still carried pane_id: %+v", calls[1])
	}
}

// Other rejections are not retried: only an unsupported pane_id argument is.
func TestRegisterAgentDoesNotRetryUnrelatedRejection(t *testing.T) {
	t.Parallel()

	var calls atomic.Int32
	server := httptest.NewServer(mockMCPHandler(t, map[string]func(args map[string]interface{}) (interface{}, *JSONRPCError){
		"register_agent": func(args map[string]interface{}) (interface{}, *JSONRPCError) {
			calls.Add(1)
			return MCPToolResult{IsError: true, Content: []MCPContentBlock{{Type: "text", Text: "program: unexpected keyword argument"}}}, nil
		},
	}))
	defer server.Close()

	c := NewClient(WithBaseURL(server.URL + "/"))
	_, err := c.RegisterAgent(context.Background(), RegisterAgentOptions{
		ProjectKey: "/data/projects/proj", Program: "opencode", Model: "m", PaneID: "%1",
	})
	if err == nil {
		t.Fatal("RegisterAgent succeeded, want the rejection")
	}
	if calls.Load() != 1 {
		t.Fatalf("register_agent calls = %d, want 1", calls.Load())
	}
}
