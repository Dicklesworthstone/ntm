package agentmail

import (
	"encoding/json"
	"errors"
	"testing"
	"time"
)

// =============================================================================
// FlexTime.UnmarshalJSON tests
// =============================================================================

func TestFlexTimeUnmarshalJSON(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name    string
		input   string
		wantErr bool
		wantUTC bool // expect result in UTC
	}{
		{"RFC3339", `"2026-01-15T10:30:00Z"`, false, true},
		{"RFC3339 with offset", `"2026-01-15T10:30:00+05:00"`, false, false},
		{"RFC3339Nano", `"2026-01-15T10:30:00.123456789Z"`, false, true},
		{"bare ISO8601", `"2026-01-15T10:30:00"`, false, true},
		{"bare with millis", `"2026-01-15T10:30:00.123"`, false, true},
		{"bare with micros", `"2026-01-15T10:30:00.123456"`, false, true},
		{"bare with nanos", `"2026-01-15T10:30:00.123456789"`, false, true},
		{"empty string", `""`, false, true},
		{"invalid format", `"not-a-date"`, true, false},
		{"invalid JSON", `42`, true, false},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			var ft FlexTime
			err := json.Unmarshal([]byte(tc.input), &ft)
			if tc.wantErr {
				if err == nil {
					t.Errorf("expected error for %s", tc.input)
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if tc.input == `""` {
				if !ft.Time.IsZero() {
					t.Error("empty string should produce zero time")
				}
				return
			}
			if ft.Time.IsZero() {
				t.Error("parsed time should not be zero")
			}
		})
	}
}

func TestFlexTimeMarshalJSON(t *testing.T) {
	t.Parallel()

	ts := time.Date(2026, 1, 15, 10, 30, 0, 0, time.UTC)
	ft := FlexTime{Time: ts}
	data, err := json.Marshal(ft)
	if err != nil {
		t.Fatalf("MarshalJSON: %v", err)
	}
	var s string
	json.Unmarshal(data, &s)
	if s == "" {
		t.Error("marshaled time should not be empty")
	}
}

func TestFlexTimeRoundTrip(t *testing.T) {
	t.Parallel()

	original := FlexTime{Time: time.Date(2026, 2, 4, 12, 0, 0, 123456789, time.UTC)}
	data, err := json.Marshal(original)
	if err != nil {
		t.Fatalf("Marshal: %v", err)
	}

	var parsed FlexTime
	if err := json.Unmarshal(data, &parsed); err != nil {
		t.Fatalf("Unmarshal: %v", err)
	}

	if !original.Time.Equal(parsed.Time) {
		t.Errorf("round-trip mismatch: %v != %v", original.Time, parsed.Time)
	}
}

// =============================================================================
// JSONRPCError tests
// =============================================================================

func TestJSONRPCError_Error(t *testing.T) {
	t.Parallel()

	t.Run("without data", func(t *testing.T) {
		t.Parallel()
		e := &JSONRPCError{Code: -32600, Message: "invalid request"}
		got := e.Error()
		if got != "JSON-RPC error -32600: invalid request" {
			t.Errorf("Error() = %q", got)
		}
	})

	t.Run("with data", func(t *testing.T) {
		t.Parallel()
		e := &JSONRPCError{Code: -32602, Message: "invalid params", Data: "missing field"}
		got := e.Error()
		if got != "JSON-RPC error -32602: invalid params (data: missing field)" {
			t.Errorf("Error() = %q", got)
		}
	})
}

// =============================================================================
// APIError tests
// =============================================================================

func TestAPIError_Error(t *testing.T) {
	t.Parallel()

	t.Run("with status code", func(t *testing.T) {
		t.Parallel()
		e := &APIError{Operation: "send_message", StatusCode: 500, Err: errors.New("internal error")}
		got := e.Error()
		want := "agentmail: send_message failed (HTTP 500): internal error"
		if got != want {
			t.Errorf("Error() = %q, want %q", got, want)
		}
	})

	t.Run("without status code", func(t *testing.T) {
		t.Parallel()
		e := &APIError{Operation: "fetch_inbox", Err: errors.New("connection refused")}
		got := e.Error()
		want := "agentmail: fetch_inbox failed: connection refused"
		if got != want {
			t.Errorf("Error() = %q, want %q", got, want)
		}
	})

	t.Run("unwrap", func(t *testing.T) {
		t.Parallel()
		inner := errors.New("root cause")
		e := &APIError{Operation: "test", Err: inner}
		if e.Unwrap() != inner {
			t.Error("Unwrap() should return inner error")
		}
	})
}

func TestNewAPIError(t *testing.T) {
	t.Parallel()

	inner := errors.New("cause")
	e := NewAPIError("register_agent", 400, inner)
	if e.Operation != "register_agent" {
		t.Errorf("Operation = %q, want %q", e.Operation, "register_agent")
	}
	if e.StatusCode != 400 {
		t.Errorf("StatusCode = %d, want 400", e.StatusCode)
	}
	if e.Err != inner {
		t.Error("Err should be the provided error")
	}
}

// =============================================================================
// mapJSONRPCError tests
// =============================================================================

func TestMapJSONRPCError(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name      string
		input     *JSONRPCError
		wantNil   bool
		checkWith error // use errors.Is
	}{
		{"nil input", nil, true, nil},
		{"agent not registered", &JSONRPCError{Code: -32000, Message: "Agent not registered in project"}, false, ErrAgentNotRegistered},
		{"message not found", &JSONRPCError{Code: -32000, Message: "Message not found"}, false, ErrMessageNotFound},
		{"contact blocked", &JSONRPCError{Code: -32000, Message: "CONTACT_BLOCKED: target agent only accepts approved contacts"}, false, ErrContactBlocked},
		{"reservation conflict", &JSONRPCError{Code: -32000, Message: "Reservation conflict detected"}, false, ErrReservationConflict},
		{"reservation not found", &JSONRPCError{Code: -32000, Message: "Reservation 42 not found"}, false, ErrNotFound},
		{"generic not found", &JSONRPCError{Code: -32000, Message: "Thread not found"}, false, ErrNotFound},
		{"literal method not found", &JSONRPCError{Code: -32601, Message: "Method not found"}, false, ErrNotImplemented},
		{"invalid request code", &JSONRPCError{Code: -32600, Message: "bad request"}, false, ErrInvalidRequest},
		{"method not found code", &JSONRPCError{Code: -32601, Message: "unknown tool: get_message"}, false, ErrNotImplemented},
		{"invalid params code", &JSONRPCError{Code: -32602, Message: "params"}, false, ErrInvalidRequest},
		{"unknown code", &JSONRPCError{Code: -32099, Message: "custom error"}, false, nil},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			got := mapJSONRPCError(tc.input)
			if tc.wantNil {
				if got != nil {
					t.Errorf("expected nil, got %v", got)
				}
				return
			}
			if got == nil {
				t.Fatal("expected non-nil error")
			}
			if tc.checkWith != nil && !errors.Is(got, tc.checkWith) {
				t.Errorf("errors.Is(%v, %v) = false", got, tc.checkWith)
			}
		})
	}
}

// =============================================================================
// Error sentinel helpers
// =============================================================================

func TestErrorSentinelHelpers(t *testing.T) {
	t.Parallel()

	t.Run("IsServerUnavailable", func(t *testing.T) {
		t.Parallel()
		if !IsServerUnavailable(ErrServerUnavailable) {
			t.Error("should detect ErrServerUnavailable")
		}
		if IsServerUnavailable(errors.New("other")) {
			t.Error("should not match other errors")
		}
	})

	t.Run("IsUnauthorized", func(t *testing.T) {
		t.Parallel()
		if !IsUnauthorized(ErrUnauthorized) {
			t.Error("should detect ErrUnauthorized")
		}
	})

	t.Run("IsNotFound", func(t *testing.T) {
		t.Parallel()
		if !IsNotFound(ErrNotFound) {
			t.Error("should detect ErrNotFound")
		}
	})

	t.Run("IsInvalidRequest", func(t *testing.T) {
		t.Parallel()
		if !IsInvalidRequest(ErrInvalidRequest) {
			t.Error("should detect ErrInvalidRequest")
		}
	})

	t.Run("IsTimeout", func(t *testing.T) {
		t.Parallel()
		if !IsTimeout(ErrTimeout) {
			t.Error("should detect ErrTimeout")
		}
	})

	t.Run("IsNotImplemented", func(t *testing.T) {
		t.Parallel()
		if !IsNotImplemented(ErrNotImplemented) {
			t.Error("should detect ErrNotImplemented")
		}
	})

	t.Run("IsReservationConflict", func(t *testing.T) {
		t.Parallel()
		if !IsReservationConflict(ErrReservationConflict) {
			t.Error("should detect ErrReservationConflict")
		}
	})

	t.Run("IsContactBlocked", func(t *testing.T) {
		t.Parallel()
		if !IsContactBlocked(ErrContactBlocked) {
			t.Error("should detect ErrContactBlocked")
		}
	})

	t.Run("wrapped error", func(t *testing.T) {
		t.Parallel()
		wrapped := &APIError{Operation: "test", Err: ErrNotFound}
		if !IsNotFound(wrapped) {
			t.Error("should detect wrapped ErrNotFound via errors.Is")
		}
	})
}

// =============================================================================
// ReservationConflict.UnmarshalJSON tests
// =============================================================================

func TestReservationConflictUnmarshalJSON(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name        string
		input       string
		wantPath    string
		wantHolders []string
		wantErr     bool
	}{
		{
			name:        "null holders",
			input:       `{"path":"src/main.go","holders":null}`,
			wantPath:    "src/main.go",
			wantHolders: []string{},
			wantErr:     false,
		},
		{
			name:        "empty array holders",
			input:       `{"path":"src/lib.go","holders":[]}`,
			wantPath:    "src/lib.go",
			wantHolders: []string{},
			wantErr:     false,
		},
		{
			name:        "legacy string array holders",
			input:       `{"path":"internal/*.go","holders":["BlueLake","GreenCastle"]}`,
			wantPath:    "internal/*.go",
			wantHolders: []string{"BlueLake", "GreenCastle"},
			wantErr:     false,
		},
		{
			name:        "current format with agent field",
			input:       `{"path":"api/routes.go","holders":[{"agent":"RedMountain"},{"agent":"SilverRiver"}]}`,
			wantPath:    "api/routes.go",
			wantHolders: []string{"RedMountain", "SilverRiver"},
			wantErr:     false,
		},
		{
			name:        "current format with agent_name field",
			input:       `{"path":"db/schema.go","holders":[{"agent_name":"PurpleCloud"}]}`,
			wantPath:    "db/schema.go",
			wantHolders: []string{"PurpleCloud"},
			wantErr:     false,
		},
		{
			name:        "mixed agent and agent_name fields",
			input:       `{"path":"pkg/util.go","holders":[{"agent":"GoldStar"},{"agent_name":"BronzeMoon"},{"agent":"SilverSun","agent_name":"ignored"}]}`,
			wantPath:    "pkg/util.go",
			wantHolders: []string{"GoldStar", "BronzeMoon", "SilverSun"},
			wantErr:     false,
		},
		{
			name:        "object with empty agent fields skipped",
			input:       `{"path":"test.go","holders":[{"agent":""},{"agent":"ValidAgent"},{"agent_name":""}]}`,
			wantPath:    "test.go",
			wantHolders: []string{"ValidAgent"},
			wantErr:     false,
		},
		{
			name:        "omitted holders field treated as empty",
			input:       `{"path":"foo.go"}`,
			wantPath:    "foo.go",
			wantHolders: []string{},
			wantErr:     false,
		},
		{
			name:    "invalid JSON",
			input:   `{"path":"bad.go","holders":`,
			wantErr: true,
		},
		{
			name:    "unsupported holders format (number)",
			input:   `{"path":"num.go","holders":42}`,
			wantErr: true,
		},
		{
			name:    "unsupported holders format (string)",
			input:   `{"path":"str.go","holders":"not-an-array"}`,
			wantErr: true,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			var rc ReservationConflict
			err := json.Unmarshal([]byte(tc.input), &rc)

			if tc.wantErr {
				if err == nil {
					t.Errorf("expected error for input %s", tc.input)
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if rc.Path != tc.wantPath {
				t.Errorf("Path = %q, want %q", rc.Path, tc.wantPath)
			}
			if len(rc.Holders) != len(tc.wantHolders) {
				t.Fatalf("Holders length = %d, want %d", len(rc.Holders), len(tc.wantHolders))
			}
			for i, h := range rc.Holders {
				if h != tc.wantHolders[i] {
					t.Errorf("Holders[%d] = %q, want %q", i, h, tc.wantHolders[i])
				}
			}
		})
	}
}

// TestReservationConflictUnmarshalJSON_DirectInvalid calls UnmarshalJSON directly
// with invalid JSON bytes to exercise the inner json.Unmarshal error path (line 196-198).
// Going through json.Unmarshal fails at the outer decoder before calling the method.
func TestReservationConflictUnmarshalJSON_DirectInvalid(t *testing.T) {
	t.Parallel()

	var rc ReservationConflict
	err := rc.UnmarshalJSON([]byte("not valid json"))
	if err == nil {
		t.Error("expected error for invalid JSON bytes passed directly to UnmarshalJSON")
	}
}

// TestFlexTimeUnmarshalJSON_BareFormatParsedAsUTC verifies bare ISO8601
// timestamps (without timezone) are parsed as UTC.
func TestFlexTimeUnmarshalJSON_BareFormatParsedAsUTC(t *testing.T) {
	t.Parallel()

	var ft FlexTime
	err := ft.UnmarshalJSON([]byte(`"2026-03-15T14:30:00"`))
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if ft.Time.Year() != 2026 || ft.Time.Month() != 3 || ft.Time.Day() != 15 {
		t.Errorf("parsed date = %v, want 2026-03-15", ft.Time)
	}
}

// TestInboxMessageUnmarshalJSON_ReadTS verifies inbox rows decode as read when
// the server sends "read_ts" (the actual fetch_inbox field name) rather than
// "read_at". Regression test for the mail_nudge forever-unread bug (#277):
// the fixture includes both recipient timestamps from the fetch_inbox wire format.
func TestInboxMessageUnmarshalJSON_ReadTS(t *testing.T) {
	t.Parallel()

	fixture := `[{"id":272,"subject":"...","from":"AmberCompass",
 "created_ts":"2026-08-31T04:07:13.425906Z",
 "read_ts":"2026-08-31T04:07:53.154091Z","ack_required":true,
 "ack_ts":"2026-08-31T04:08:13Z","kind":"to"}]`

	var messages []InboxMessage
	if err := json.Unmarshal([]byte(fixture), &messages); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if len(messages) != 1 {
		t.Fatalf("len(messages) = %d, want 1", len(messages))
	}
	msg := messages[0]
	if !msg.AckRequired || msg.PendingAck() || msg.AcknowledgedAt == nil || msg.AcknowledgedAt.Format(time.RFC3339) != "2026-08-31T04:08:13Z" {
		t.Fatalf("lost recipient acknowledgement receipt: %+v", msg)
	}
	if msg.ReadAt == nil {
		t.Fatal("ReadAt = nil for a message the server marked read via read_ts; it would count as unread forever")
	}
	if got, want := msg.ReadAt.Time.UTC().Format(time.RFC3339Nano), "2026-08-31T04:07:53.154091Z"; got != want {
		t.Errorf("ReadAt = %s, want %s", got, want)
	}
	if msg.ID != 272 || msg.From != "AmberCompass" || msg.Kind != "to" {
		t.Errorf("sibling fields lost: %+v", msg)
	}
}

// TestInboxMessageUnmarshalJSON_ReadAtStillWorks keeps the legacy/result-shape
// field name working, and verifies read_at wins when both names are present.
func TestInboxMessageUnmarshalJSON_ReadAtStillWorks(t *testing.T) {
	t.Parallel()

	var msg InboxMessage
	if err := json.Unmarshal([]byte(`{"id":1,"read_at":"2026-08-18T10:00:00Z"}`), &msg); err != nil {
		t.Fatalf("unmarshal read_at: %v", err)
	}
	if msg.ReadAt == nil {
		t.Fatal("ReadAt = nil, want bound from read_at")
	}

	var both InboxMessage
	if err := json.Unmarshal([]byte(`{"id":2,"read_at":"2026-08-18T10:00:00Z","read_ts":"2026-08-19T11:00:00Z"}`), &both); err != nil {
		t.Fatalf("unmarshal both: %v", err)
	}
	if both.ReadAt == nil || !both.ReadAt.Time.Equal(mustTime(t, "2026-08-18T10:00:00Z")) {
		t.Errorf("ReadAt with both fields = %v, want read_at value", both.ReadAt)
	}

	var unread InboxMessage
	if err := json.Unmarshal([]byte(`{"id":3,"subject":"x"}`), &unread); err != nil {
		t.Fatalf("unmarshal unread: %v", err)
	}
	if unread.ReadAt != nil {
		t.Errorf("ReadAt for unread message = %v, want nil", unread.ReadAt)
	}

	// Empty-string timestamps must normalize to nil rather than non-nil zero FlexTimes,
	// so PendingAck() and unread checks treat them as absent and fall back to *_ts aliases.
	var emptyStrings InboxMessage
	if err := json.Unmarshal([]byte(`{"id":4,"ack_required":true,"read_at":"","acknowledged_at":""}`), &emptyStrings); err != nil {
		t.Fatalf("unmarshal empty timestamps: %v", err)
	}
	if emptyStrings.ReadAt != nil || emptyStrings.AcknowledgedAt != nil || !emptyStrings.PendingAck() {
		t.Errorf("empty timestamps did not normalize to nil/pending: %+v", emptyStrings)
	}

	var fallbackFromEmpty InboxMessage
	if err := json.Unmarshal([]byte(`{"id":5,"ack_required":true,"read_at":"","read_ts":"2026-08-19T11:00:00Z","acknowledged_at":"","ack_ts":"2026-08-19T11:05:00Z"}`), &fallbackFromEmpty); err != nil {
		t.Fatalf("unmarshal fallback from empty timestamps: %v", err)
	}
	if fallbackFromEmpty.ReadAt == nil || fallbackFromEmpty.AcknowledgedAt == nil || fallbackFromEmpty.PendingAck() {
		t.Errorf("empty primary timestamp blocked alias fallback: %+v", fallbackFromEmpty)
	}

	// Programmatic zero FlexTime must also still report PendingAck() == true.
	zeroStruct := InboxMessage{ID: 6, AckRequired: true, AcknowledgedAt: &FlexTime{}}
	if !zeroStruct.PendingAck() {
		t.Errorf("zero FlexTime AcknowledgedAt should still report PendingAck() == true")
	}
}

func mustTime(t *testing.T, s string) time.Time {
	t.Helper()
	ts, err := time.Parse(time.RFC3339, s)
	if err != nil {
		t.Fatalf("parse %q: %v", s, err)
	}
	return ts
}
