package agentmail

import (
	"errors"
	"fmt"
	"strings"
)

// Common errors returned by the Agent Mail client.
var (
	// ErrServerUnavailable is returned when the Agent Mail server is not reachable.
	ErrServerUnavailable = errors.New("agent mail server unavailable")

	// ErrUnauthorized is returned when the bearer token is invalid or missing.
	ErrUnauthorized = errors.New("unauthorized: invalid or missing bearer token")

	// ErrNotFound is returned when a requested resource doesn't exist.
	ErrNotFound = errors.New("resource not found")

	// ErrInvalidRequest is returned when the request parameters are invalid.
	ErrInvalidRequest = errors.New("invalid request parameters")

	// ErrTimeout is returned when a request times out.
	ErrTimeout = errors.New("request timed out")

	// ErrNotImplemented is returned when the connected Agent Mail server does not
	// expose the requested MCP capability.
	ErrNotImplemented = errors.New("operation not supported by agent mail")

	// ErrAgentNotRegistered is returned when trying to use an unregistered agent.
	ErrAgentNotRegistered = errors.New("agent not registered")

	// ErrMessageNotFound is returned when a message ID doesn't exist.
	ErrMessageNotFound = errors.New("message not found")

	// ErrReservationConflict is returned when a file reservation conflicts with existing ones.
	ErrReservationConflict = errors.New("file reservation conflict")

	// ErrContactBlocked is returned when a contact policy blocks communication.
	ErrContactBlocked = errors.New("contact blocked")

	// ErrTransientBusy is returned when the server reports a temporary busy
	// condition (e.g. non-atomic create_agent_identity partially completed).
	// Callers should retry with backoff rather than treating this as a hard failure.
	ErrTransientBusy = errors.New("resource temporarily busy")
)

// JSONRPCError represents a JSON-RPC 2.0 error response.
type JSONRPCError struct {
	Code    int         `json:"code"`
	Message string      `json:"message"`
	Data    interface{} `json:"data,omitempty"`
}

// ToolRejectionError marks an MCP exchange that completed with the server
// explicitly rejecting the tool call (isError in the tool result envelope).
// Unlike a transport failure or timeout, the server provably received the
// request and refused it, so the requested side effect did not happen.
// Callers holding crash-recovery barriers around external side effects can
// treat this as a safe "no actuation" outcome instead of outcome-unknown.
type ToolRejectionError struct {
	Err error
}

// Error implements the error interface.
func (e *ToolRejectionError) Error() string {
	if e == nil || e.Err == nil {
		return "agent mail tool rejected the request"
	}
	return e.Err.Error()
}

// Unwrap returns the underlying error for errors.Is/As support.
func (e *ToolRejectionError) Unwrap() error {
	if e == nil {
		return nil
	}
	return e.Err
}

// IsToolRejection reports whether the server completed the MCP exchange with
// an explicit tool-level rejection. Transport errors, timeouts, and
// response-decode failures are deliberately excluded: their side-effect
// outcome is ambiguous.
func IsToolRejection(err error) bool {
	var rejection *ToolRejectionError
	return errors.As(err, &rejection)
}

// Error implements the error interface.
func (e *JSONRPCError) Error() string {
	if e.Data != nil {
		return fmt.Sprintf("JSON-RPC error %d: %s (data: %v)", e.Code, e.Message, e.Data)
	}
	return fmt.Sprintf("JSON-RPC error %d: %s", e.Code, e.Message)
}

// APIError wraps errors from the Agent Mail API with additional context.
type APIError struct {
	Operation  string // The operation that failed (e.g., "send_message")
	StatusCode int    // HTTP status code (0 if not HTTP error)
	Err        error  // Underlying error
}

// Error implements the error interface.
func (e *APIError) Error() string {
	if e.StatusCode > 0 {
		return fmt.Sprintf("agentmail: %s failed (HTTP %d): %v", e.Operation, e.StatusCode, e.Err)
	}
	return fmt.Sprintf("agentmail: %s failed: %v", e.Operation, e.Err)
}

// Unwrap returns the underlying error for errors.Is/As support.
func (e *APIError) Unwrap() error {
	return e.Err
}

// NewAPIError creates a new APIError.
func NewAPIError(operation string, statusCode int, err error) *APIError {
	return &APIError{
		Operation:  operation,
		StatusCode: statusCode,
		Err:        err,
	}
}

// IsServerUnavailable returns true if the error indicates the server is unavailable.
func IsServerUnavailable(err error) bool {
	return errors.Is(err, ErrServerUnavailable)
}

// IsUnauthorized returns true if the error indicates an authentication failure.
func IsUnauthorized(err error) bool {
	return errors.Is(err, ErrUnauthorized)
}

// IsNotFound returns true if the error indicates a resource was not found.
func IsNotFound(err error) bool {
	return errors.Is(err, ErrNotFound)
}

// IsInvalidRequest returns true if the error indicates invalid request parameters.
func IsInvalidRequest(err error) bool {
	return errors.Is(err, ErrInvalidRequest)
}

// IsTimeout returns true if the error indicates a request timeout.
func IsTimeout(err error) bool {
	return errors.Is(err, ErrTimeout)
}

// IsNotImplemented returns true if the error indicates an unsupported operation.
func IsNotImplemented(err error) bool {
	return errors.Is(err, ErrNotImplemented)
}

// IsReservationConflict returns true if the error indicates a file reservation conflict.
func IsReservationConflict(err error) bool {
	return errors.Is(err, ErrReservationConflict)
}

// IsPureReservationConflict reports whether err represents solely reservation
// conflict error(s) without any joined or wrapped verification, transport, or
// other non-conflict failure (e.g. ErrReservationUnverified or context errors).
func IsPureReservationConflict(err error) bool {
	return isPureReservationConflictDepth(err, 0)
}

func isPureReservationConflictDepth(err error, depth int) bool {
	if err == nil || depth > 32 || errors.Is(err, ErrReservationUnverified) {
		return false
	}
	if err == ErrReservationConflict {
		return true
	}
	switch e := err.(type) {
	case interface{ Unwrap() []error }:
		subs := e.Unwrap()
		found := false
		for _, sub := range subs {
			if sub == nil {
				continue
			}
			found = true
			if !isPureReservationConflictDepth(sub, depth+1) {
				return false
			}
		}
		return found
	case interface{ Unwrap() error }:
		if inner := e.Unwrap(); inner != nil {
			return isPureReservationConflictDepth(inner, depth+1)
		}
		return IsReservationConflict(err)
	default:
		return IsReservationConflict(err)
	}
}

// IsContactBlocked returns true if the error indicates a contact policy block.
func IsContactBlocked(err error) bool {
	return errors.Is(err, ErrContactBlocked)
}

// IsTransientBusy returns true if the error indicates a temporary busy condition
// that should be retried.
func IsTransientBusy(err error) bool {
	return errors.Is(err, ErrTransientBusy)
}

// mapJSONRPCError converts JSON-RPC error codes to Go errors.
func mapJSONRPCError(rpcErr *JSONRPCError) error {
	if rpcErr == nil {
		return nil
	}

	// Map application-specific errors by message content (heuristic)
	msg := strings.ToLower(rpcErr.Message)
	switch {
	case strings.Contains(msg, "agent not registered"):
		return fmt.Errorf("%w: %s", ErrAgentNotRegistered, rpcErr.Message)
	case strings.Contains(msg, "message not found"):
		return fmt.Errorf("%w: %s", ErrMessageNotFound, rpcErr.Message)
	case strings.Contains(msg, "contact_blocked") || (strings.Contains(msg, "contact") && strings.Contains(msg, "blocked")):
		return fmt.Errorf("%w: %s", ErrContactBlocked, rpcErr.Message)
	case strings.Contains(msg, "conflict") && strings.Contains(msg, "reservation"):
		return fmt.Errorf("%w: %s", ErrReservationConflict, rpcErr.Message)
	case strings.Contains(msg, "not found") && !strings.Contains(msg, "method not found"):
		return fmt.Errorf("%w: %s", ErrNotFound, rpcErr.Message)
	case strings.Contains(msg, "busy") || strings.Contains(msg, "temporarily unavailable"):
		return fmt.Errorf("%w: %s", ErrTransientBusy, rpcErr.Message)
	case strings.Contains(msg, "timed out") || strings.Contains(msg, "timeout") || strings.Contains(msg, "deadline exceeded"):
		return fmt.Errorf("%w: %s", ErrTimeout, rpcErr.Message)
	}

	// Map common JSON-RPC error codes
	switch rpcErr.Code {
	case -32600:
		return fmt.Errorf("%w: %s", ErrInvalidRequest, rpcErr.Message)
	case -32601:
		return fmt.Errorf("%w: %s", ErrNotImplemented, rpcErr.Message)
	case -32602:
		return fmt.Errorf("%w: %s", ErrInvalidRequest, rpcErr.Message)
	default:
		// Return the raw error for application-specific codes
		return rpcErr
	}
}
