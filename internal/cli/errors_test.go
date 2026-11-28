package cli

import (
	"bytes"
	"encoding/json"
	"testing"
	"time"
)

// TestIsErrorLine tests the error pattern matching logic
func TestIsErrorLine(t *testing.T) {
	tests := []struct {
		name      string
		line      string
		wantMatch bool
		wantType  string
	}{
		// Python errors
		{
			name:      "python_traceback",
			line:      "Traceback (most recent call last):",
			wantMatch: true,
			wantType:  "traceback",
		},
		{
			name:      "python_file_not_found",
			line:      "FileNotFoundError: [Errno 2] No such file or directory: 'test.txt'",
			wantMatch: true,
			wantType:  "exception",
		},
		{
			name:      "python_import_error",
			line:      "ImportError: No module named 'nonexistent'",
			wantMatch: true,
			wantType:  "exception",
		},
		{
			name:      "python_type_error",
			line:      "TypeError: 'NoneType' object is not subscriptable",
			wantMatch: true,
			wantType:  "exception",
		},
		{
			name:      "python_value_error",
			line:      "ValueError: invalid literal for int() with base 10: 'abc'",
			wantMatch: true,
			wantType:  "exception",
		},
		{
			name:      "python_key_error",
			line:      "KeyError: 'missing_key'",
			wantMatch: true,
			wantType:  "exception",
		},
		{
			name:      "python_attribute_error",
			line:      "AttributeError: 'str' object has no attribute 'foo'",
			wantMatch: true,
			wantType:  "exception",
		},

		// Go errors
		{
			name:      "go_panic",
			line:      "panic: runtime error: index out of range [5] with length 3",
			wantMatch: true,
			wantType:  "panic",
		},
		{
			name:      "go_goroutine_panic",
			line:      "goroutine 1 [running]:",
			wantMatch: true,
			wantType:  "panic",
		},
		{
			name:      "go_fatal",
			line:      "fatal error: concurrent map writes",
			wantMatch: true,
			wantType:  "fatal",
		},

		// JavaScript/Node errors
		{
			name:      "js_type_error",
			line:      "TypeError: Cannot read property 'x' of undefined",
			wantMatch: true,
			wantType:  "exception",
		},
		{
			name:      "js_reference_error",
			line:      "ReferenceError: someVar is not defined",
			wantMatch: true,
			wantType:  "exception",
		},
		{
			name:      "js_enoent",
			line:      "Error: ENOENT: no such file or directory, open 'missing.txt'",
			wantMatch: true,
			wantType:  "error",
		},
		{
			name:      "js_eacces",
			line:      "Error: EACCES: permission denied, open '/root/secret'",
			wantMatch: true,
			wantType:  "error",
		},

		// Rust errors
		{
			name:      "rust_panic",
			line:      "thread 'main' panicked at 'called unwrap on None'",
			wantMatch: true,
			wantType:  "panic",
		},
		{
			name:      "rust_error_code",
			line:      "error[E0382]: borrow of moved value",
			wantMatch: true,
			wantType:  "error",
		},

		// Generic error patterns
		{
			name:      "error_colon",
			line:      "error: something went wrong",
			wantMatch: true,
			wantType:  "error",
		},
		{
			name:      "Error_colon_uppercase",
			line:      "Error: configuration invalid",
			wantMatch: true,
			wantType:  "error",
		},
		{
			name:      "ERROR_prefix",
			line:      "ERROR: database connection failed",
			wantMatch: true,
			wantType:  "error",
		},
		{
			name:      "FATAL_prefix",
			line:      "FATAL: out of memory",
			wantMatch: true,
			wantType:  "fatal",
		},
		{
			name:      "CRITICAL_prefix",
			line:      "CRITICAL: system failure detected",
			wantMatch: true,
			wantType:  "critical",
		},

		// Build/test failures
		{
			name:      "failed_lowercase",
			line:      "test failed: expected 5 got 3",
			wantMatch: true,
			wantType:  "failed",
		},
		{
			name:      "FAILED_uppercase",
			line:      "FAILED tests/test_auth.py::test_login",
			wantMatch: true,
			wantType:  "failed",
		},
		{
			name:      "FAIL_test",
			line:      "FAIL github.com/example/pkg",
			wantMatch: true,
			wantType:  "failed",
		},
		{
			name:      "go_test_fail",
			line:      "--- FAIL: TestSomething (0.00s)",
			wantMatch: true,
			wantType:  "failed",
		},
		{
			name:      "build_failed",
			line:      "build failed: compilation error in main.go",
			wantMatch: true,
			wantType:  "failed",
		},
		{
			name:      "compilation_failed",
			line:      "compilation failed with 3 errors",
			wantMatch: true,
			wantType:  "failed",
		},

		// Exit codes
		{
			name:      "exit_code_1",
			line:      "Process exited with code 1",
			wantMatch: true,
			wantType:  "exit",
		},
		{
			name:      "exit_status",
			line:      "exit status 127",
			wantMatch: true,
			wantType:  "exit",
		},
		{
			name:      "exited_with_code",
			line:      "Command exited with code 2",
			wantMatch: true,
			wantType:  "exit",
		},

		{
			name:      "javascript_stack_frame",
			line:      "    at doThing (/tmp/app.js:10:5)",
			wantMatch: true,
			wantType:  "stacktrace",
		},

		// Agent-specific errors
		{
			name:      "rate_limit",
			line:      "API rate limit exceeded, please try again later",
			wantMatch: true,
			wantType:  "rate_limit",
		},
		{
			name:      "rate_limit_429",
			line:      "Received 429 Too Many Requests",
			wantMatch: true,
			wantType:  "rate_limit",
		},
		{
			name:      "context_limit",
			line:      "context window exceeded, conversation too long",
			wantMatch: true,
			wantType:  "context_limit",
		},
		{
			name:      "context_full",
			line:      "Error: context full, please compact",
			wantMatch: true,
			wantType:  "error", // matches "Error:" pattern first, before context_limit
		},
		{
			name:      "context_limit_specific",
			line:      "context window exceeded, cannot continue",
			wantMatch: true,
			wantType:  "context_limit",
		},

		// Non-errors (should NOT match)
		{
			name:      "normal_output",
			line:      "Building project...",
			wantMatch: false,
			wantType:  "",
		},
		{
			name:      "info_message",
			line:      "INFO: Starting server on port 8080",
			wantMatch: false,
			wantType:  "",
		},
		{
			name:      "success_message",
			line:      "All tests passed",
			wantMatch: false,
			wantType:  "",
		},
		{
			name:      "exit_code_0",
			line:      "Process exited with code 0",
			wantMatch: false,
			wantType:  "",
		},
		{
			name:      "debug_output",
			line:      "DEBUG: processing request",
			wantMatch: false,
			wantType:  "",
		},
		{
			name:      "warning_not_error",
			line:      "warning: unused variable",
			wantMatch: false,
			wantType:  "",
		},
		{
			name:      "empty_line",
			line:      "",
			wantMatch: false,
			wantType:  "",
		},
		{
			name:      "whitespace_only",
			line:      "   \t  ",
			wantMatch: false,
			wantType:  "",
		},
		{
			name:      "error_in_context",
			line:      "The word error appears in a sentence about documentation.",
			wantMatch: false,
			wantType:  "",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Logf("[TEST] Line: %q", tt.line)

			gotMatch, gotType := isErrorLine(tt.line)

			t.Logf("[TEST] isError=%v, matchType=%q (expected: match=%v, type=%q)",
				gotMatch, gotType, tt.wantMatch, tt.wantType)

			if gotMatch != tt.wantMatch {
				t.Errorf("isErrorLine() match = %v, want %v", gotMatch, tt.wantMatch)
			}
			if tt.wantMatch && gotType != tt.wantType {
				t.Errorf("isErrorLine() type = %q, want %q", gotType, tt.wantType)
			}
			if !tt.wantMatch && gotType != "" {
				t.Errorf("isErrorLine() type = %q, want empty for non-match", gotType)
			}
		})
	}
}

func TestErrorsCmdRejectsUnsupportedTemporalFlags(t *testing.T) {
	for _, args := range [][]string{{"--since", "5m"}, {"--follow"}} {
		cmd := newErrorsCmd()
		cmd.SetArgs(args)

		if err := cmd.Execute(); err == nil {
			t.Fatalf("errors %v succeeded, want unsupported flag error", args)
		}
	}
}

// TestErrorsResultJSON tests JSON serialization of ErrorsResult
func TestErrorsResultJSON(t *testing.T) {
	now := time.Now()

	result := ErrorsResult{
		Session: "test_session",
		Errors: []ErrorEntry{
			{
				Timestamp: now,
				Session:   "test_session",
				Pane:      "test_session__cc_1",
				PaneIndex: 1,
				Line:      42,
				Content:   "Error: test error",
				MatchType: "error",
				AgentType: "claude",
				Context:   []string{"line 41", "line 43"},
			},
			{
				Timestamp: now,
				Session:   "test_session",
				Pane:      "test_session__cod_1",
				PaneIndex: 2,
				Line:      100,
				Content:   "panic: nil pointer dereference",
				MatchType: "panic",
				AgentType: "codex",
			},
		},
		TotalErrors: 2,
		TotalLines:  500,
		PaneCount:   3,
		Timestamp:   now,
	}

	data, err := json.Marshal(result)
	if err != nil {
		t.Fatalf("Failed to marshal ErrorsResult: %v", err)
	}

	t.Logf("[TEST] JSON output: %s", string(data))

	// Verify key fields are present in JSON
	var parsed map[string]interface{}
	if err := json.Unmarshal(data, &parsed); err != nil {
		t.Fatalf("Failed to parse JSON: %v", err)
	}

	// Check required fields
	requiredFields := []string{"session", "errors", "total_errors", "total_lines_searched", "panes_searched", "timestamp"}
	for _, field := range requiredFields {
		if _, ok := parsed[field]; !ok {
			t.Errorf("JSON missing required field: %s", field)
		}
	}

	// Verify session
	if parsed["session"] != "test_session" {
		t.Errorf("session = %v, want test_session", parsed["session"])
	}

	// Verify total_errors
	if int(parsed["total_errors"].(float64)) != 2 {
		t.Errorf("total_errors = %v, want 2", parsed["total_errors"])
	}

	// Verify errors array
	errorsArr, ok := parsed["errors"].([]interface{})
	if !ok {
		t.Error("errors is not an array")
	} else if len(errorsArr) != 2 {
		t.Errorf("errors has %d items, want 2", len(errorsArr))
	}
}

// TestErrorsResultText tests human-readable text output
func TestErrorsResultText(t *testing.T) {
	now := time.Now()

	t.Run("with_errors", func(t *testing.T) {
		result := ErrorsResult{
			Session: "test_session",
			Errors: []ErrorEntry{
				{
					Timestamp: now,
					Pane:      "test_session__cc_1",
					PaneIndex: 1,
					Line:      42,
					Content:   "Error: test error",
					MatchType: "error",
					AgentType: "claude",
				},
			},
			TotalErrors: 1,
			TotalLines:  100,
			PaneCount:   2,
			Timestamp:   now,
		}

		var buf bytes.Buffer
		err := result.Text(&buf)
		if err != nil {
			t.Fatalf("Text() failed: %v", err)
		}

		output := buf.String()
		t.Logf("[TEST] Text output:\n%s", output)

		// Verify key content
		if !bytes.Contains(buf.Bytes(), []byte("1 error(s)")) {
			t.Error("Text output missing error count")
		}
		if !bytes.Contains(buf.Bytes(), []byte("test_session")) {
			t.Error("Text output missing session name")
		}
	})

	t.Run("no_errors", func(t *testing.T) {
		result := ErrorsResult{
			Session:     "test_session",
			Errors:      []ErrorEntry{},
			TotalErrors: 0,
			TotalLines:  100,
			PaneCount:   2,
			Timestamp:   now,
		}

		var buf bytes.Buffer
		err := result.Text(&buf)
		if err != nil {
			t.Fatalf("Text() failed: %v", err)
		}

		output := buf.String()
		t.Logf("[TEST] Text output:\n%s", output)

		if !bytes.Contains(buf.Bytes(), []byte("No errors found")) {
			t.Error("Text output missing 'No errors found' message")
		}
	})
}

// TestErrorEntryFields tests that ErrorEntry struct fields are properly populated
func TestErrorEntryFields(t *testing.T) {
	now := time.Now()

	entry := ErrorEntry{
		Timestamp: now,
		Session:   "test_session",
		Pane:      "test_session__cc_1",
		PaneIndex: 1,
		Line:      42,
		Content:   "Error: test error message",
		MatchType: "error",
		Context:   []string{"before line", "after line"},
		AgentType: "claude",
	}

	t.Logf("[TEST] ErrorEntry: %+v", entry)

	// Verify all fields
	if entry.Timestamp.IsZero() {
		t.Error("Timestamp should not be zero")
	}
	if entry.Session == "" {
		t.Error("Session should not be empty")
	}
	if entry.Pane == "" {
		t.Error("Pane should not be empty")
	}
	if entry.PaneIndex != 1 {
		t.Errorf("PaneIndex = %d, want 1", entry.PaneIndex)
	}
	if entry.Line != 42 {
		t.Errorf("Line = %d, want 42", entry.Line)
	}
	if entry.Content == "" {
		t.Error("Content should not be empty")
	}
	if entry.MatchType == "" {
		t.Error("MatchType should not be empty")
	}
	if len(entry.Context) != 2 {
		t.Errorf("Context has %d items, want 2", len(entry.Context))
	}
	if entry.AgentType == "" {
		t.Error("AgentType should not be empty")
	}
}

// TestPatternCoverage ensures all defined pattern types are tested
func TestPatternCoverage(t *testing.T) {
	// Map of match types to whether we've tested them
	testedTypes := make(map[string]bool)

	// Collect all pattern types from errorsCommandPatterns
	for _, p := range errorsCommandPatterns {
		testedTypes[p.MatchType] = false
	}

	t.Logf("[TEST] Pattern types to cover: %v", testedTypes)

	// Test lines that should match each pattern type
	testCases := map[string]string{
		"traceback":     "Traceback (most recent call last):",
		"exception":     "TypeError: cannot convert",
		"panic":         "panic: runtime error",
		"fatal":         "fatal error: all goroutines asleep",
		"error":         "error: compilation failed",
		"failed":        "build failed: syntax error",
		"exit":          "exit status 1",
		"stacktrace":    "at doThing (/tmp/app.js:10:5)",
		"rate_limit":    "rate limit exceeded",
		"context_limit": "context window exceeded",
		"critical":      "CRITICAL: system failure",
	}

	for expectedType, testLine := range testCases {
		matched, actualType := isErrorLine(testLine)
		t.Logf("[TEST] Pattern %q: line=%q matched=%v type=%q",
			expectedType, testLine, matched, actualType)

		if !matched {
			t.Errorf("Pattern %q not matched by line: %q", expectedType, testLine)
		}
		if actualType != expectedType {
			t.Errorf("Line %q matched as %q, expected %q", testLine, actualType, expectedType)
		}
		testedTypes[expectedType] = true
	}

	// Report any untested pattern types.
	for pType, tested := range testedTypes {
		if !tested && pType != "agent_error" {
			t.Errorf("Pattern type %q has no test coverage", pType)
		}
	}
}

// TestContextExtraction tests context line handling around errors
func TestContextExtraction(t *testing.T) {
	// Simulate the context extraction logic used in runErrors
	lines := []string{
		"line 0: setup",
		"line 1: initialization",
		"line 2: processing start",
		"line 3: Error: something failed",
		"line 4: cleanup start",
		"line 5: cleanup done",
		"line 6: shutdown",
	}

	errorLineIndex := 3
	contextLines := 2

	// Extract context before
	var before []string
	for j := errorLineIndex - contextLines; j < errorLineIndex && j >= 0; j++ {
		before = append(before, lines[j])
	}

	// Extract context after
	var after []string
	for j := errorLineIndex + 1; j <= errorLineIndex+contextLines && j < len(lines); j++ {
		after = append(after, lines[j])
	}

	t.Logf("[TEST] Error at line %d: %q", errorLineIndex, lines[errorLineIndex])
	t.Logf("[TEST] Context before: %v", before)
	t.Logf("[TEST] Context after: %v", after)

	// Verify context extraction
	if len(before) != 2 {
		t.Errorf("Expected 2 lines before, got %d", len(before))
	}
	if len(after) != 2 {
		t.Errorf("Expected 2 lines after, got %d", len(after))
	}

	// Verify specific lines
	if before[0] != "line 1: initialization" {
		t.Errorf("before[0] = %q, want 'line 1: initialization'", before[0])
	}
	if before[1] != "line 2: processing start" {
		t.Errorf("before[1] = %q, want 'line 2: processing start'", before[1])
	}
	if after[0] != "line 4: cleanup start" {
		t.Errorf("after[0] = %q, want 'line 4: cleanup start'", after[0])
	}
	if after[1] != "line 5: cleanup done" {
		t.Errorf("after[1] = %q, want 'line 5: cleanup done'", after[1])
	}
}

// TestEdgeCases tests boundary conditions and edge cases
func TestEdgeCases(t *testing.T) {
	t.Run("context_at_start_of_file", func(t *testing.T) {
		lines := []string{
			"Error: first line is error",
			"line 2",
			"line 3",
		}

		errorLineIndex := 0
		contextLines := 2

		var before []string
		for j := errorLineIndex - contextLines; j < errorLineIndex && j >= 0; j++ {
			before = append(before, lines[j])
		}

		t.Logf("[TEST] before context at start: %v", before)

		// Should have no lines before when error is first line
		if len(before) != 0 {
			t.Errorf("Expected 0 lines before, got %d", len(before))
		}
	})

	t.Run("context_at_end_of_file", func(t *testing.T) {
		lines := []string{
			"line 1",
			"line 2",
			"Error: last line is error",
		}

		errorLineIndex := 2
		contextLines := 2

		var after []string
		for j := errorLineIndex + 1; j <= errorLineIndex+contextLines && j < len(lines); j++ {
			after = append(after, lines[j])
		}

		t.Logf("[TEST] after context at end: %v", after)

		// Should have no lines after when error is last line
		if len(after) != 0 {
			t.Errorf("Expected 0 lines after, got %d", len(after))
		}
	})

	t.Run("very_long_error_line", func(t *testing.T) {
		// Test that very long lines don't cause issues
		longLine := "Error: " + string(make([]byte, 10000))
		matched, matchType := isErrorLine(longLine)

		t.Logf("[TEST] long line matched=%v type=%q", matched, matchType)

		if !matched {
			t.Error("Long line should still match error pattern")
		}
	})

	t.Run("unicode_in_error", func(t *testing.T) {
		line := "Error: ファイルが見つかりません (file not found)"
		matched, matchType := isErrorLine(line)

		t.Logf("[TEST] unicode line matched=%v type=%q", matched, matchType)

		if !matched {
			t.Error("Unicode content should still match")
		}
	})
}

func TestErrorsResultText_AsymmetricTopContext(t *testing.T) {
	t.Parallel()
	// Error on line 2 with ContextLines=2 has 1 line before and 2 lines after.
	result := ErrorsResult{
		Session: "proj",
		Errors: []ErrorEntry{
			{
				Session:          "proj",
				Pane:             "proj__cc_1",
				PaneIndex:        1,
				Line:             2,
				Content:          "Error: boom",
				MatchType:        "error",
				AgentType:        "claude",
				Context:          []string{"line 1 before", "line 3 after", "line 4 after"},
				contextBefore:    1,
				contextBeforeSet: true,
			},
		},
		TotalErrors: 1,
		TotalLines:  4,
		PaneCount:   1,
	}
	var buf bytes.Buffer
	if err := result.Text(&buf); err != nil {
		t.Fatalf("Text() failed: %v", err)
	}
	out := buf.String()
	if !bytes.Contains(buf.Bytes(), []byte("1-")) || !bytes.Contains(buf.Bytes(), []byte("line 1 before")) {
		t.Fatalf("expected line 1 before context in output:\n%s", out)
	}
	if !bytes.Contains(buf.Bytes(), []byte("3-")) || !bytes.Contains(buf.Bytes(), []byte("4-")) {
		t.Fatalf("expected lines 3 and 4 after context in output:\n%s", out)
	}
}
