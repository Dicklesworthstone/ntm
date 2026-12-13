package robot

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/Dicklesworthstone/ntm/internal/alerts"
	"github.com/Dicklesworthstone/ntm/internal/bv"
	"github.com/Dicklesworthstone/ntm/internal/config"
	ntmctx "github.com/Dicklesworthstone/ntm/internal/context"
	"github.com/Dicklesworthstone/ntm/internal/events"
	"github.com/Dicklesworthstone/ntm/internal/history"
	"github.com/Dicklesworthstone/ntm/internal/redaction"
	"github.com/Dicklesworthstone/ntm/internal/robot/adapters"
	"github.com/Dicklesworthstone/ntm/internal/state"
	"github.com/Dicklesworthstone/ntm/internal/tmux"
	"github.com/Dicklesworthstone/ntm/internal/worksource"
	"github.com/Dicklesworthstone/ntm/tests/testutil"
)

func ptrInt64(v int64) *int64 { return &v }

func diagnosticSectionByKind(sections []InspectDiagnosticSection, kind string) *InspectDiagnosticSection {
	for i := range sections {
		if sections[i].Kind == kind {
			return &sections[i]
		}
	}
	return nil
}

func TestFormatTerseLine_FeedUnavailableMarker(t *testing.T) {
	t.Parallel()
	state := TerseState{
		Session:           "proj",
		ActiveAgents:      2,
		TotalAgents:       2,
		AttentionAction:   0,
		AttentionInterest: 0,
	}

	line := formatTerseLine(state, "feed:unavail")
	if !strings.Contains(line, "|T:feed:unavail") {
		t.Fatalf("formatTerseLine() = %q, want feed unavailable marker", line)
	}

	clearLine := formatTerseLine(state, "clear")
	if strings.Contains(clearLine, "|T:") {
		t.Fatalf("formatTerseLine() with clear hint = %q, want no extra marker", clearLine)
	}
}

func TestPrintDashboardMarkdown_IncludesAttentionSection(t *testing.T) {
	output := DashboardOutput{
		RobotResponse: NewRobotResponse(true),
		GeneratedAt:   time.Unix(1700000000, 0).UTC(),
		Fleet:         "ntm",
		System: SystemInfo{
			Version:   "test-version",
			GoVersion: "go1.test",
			OS:        "linux",
			Arch:      "amd64",
		},
		Summary: StatusSummary{},
		Agents:  []SnapshotSession{},
		Attention: &SnapshotAttentionSummary{
			TotalEvents:         4,
			ActionRequiredCount: 2,
			InterestingCount:    1,
			TopItems: []SnapshotAttentionItem{
				{Cursor: 12, Severity: string(SeverityWarning), Category: string(EventCategoryAlert), Summary: "agent stalled in proj"},
			},
			ByCategoryCount: map[string]int{
				string(EventCategoryAlert): 2,
				string(EventCategoryAgent): 2,
			},
			UnsupportedSignals: []string{"bead_orphaned"},
			NextSteps: []NextAction{
				{Action: "robot-attention", Args: "--robot-attention --attention-cursor=12", Reason: "Continue the operator loop"},
			},
		},
	}

	rendered, err := captureStdout(t, func() error { return printDashboardMarkdown(output) })
	if err != nil {
		t.Fatalf("printDashboardMarkdown() error = %v", err)
	}
	if !strings.Contains(rendered, "## Attention") {
		t.Fatalf("dashboard markdown missing attention section:\n%s", rendered)
	}
	if !strings.Contains(rendered, "| Attention | 2 action-required, 1 interesting |") {
		t.Fatalf("dashboard markdown missing attention headline:\n%s", rendered)
	}
	if !strings.Contains(rendered, "agent stalled in proj") {
		t.Fatalf("dashboard markdown missing frontier item:\n%s", rendered)
	}
	if !strings.Contains(rendered, "robot-attention") {
		t.Fatalf("dashboard markdown missing next-step command:\n%s", rendered)
	}
	if !strings.Contains(rendered, "bead_orphaned") {
		t.Fatalf("dashboard markdown missing unsupported signal:\n%s", rendered)
	}
}

// =============================================================================
// Helper Function Tests
// =============================================================================

func TestDetectErrors(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name     string
		lines    []string
		expected []string
	}{
		{
			name:     "no errors",
			lines:    []string{"normal line", "another line", "all good"},
			expected: nil,
		},
		{
			name:     "error colon",
			lines:    []string{"error: something went wrong", "normal"},
			expected: []string{"error: something went wrong"},
		},
		{
			name:     "Error capitalized",
			lines:    []string{"Error: file not found", "normal"},
			expected: []string{"Error: file not found"},
		},
		{
			name:     "ERROR uppercase",
			lines:    []string{"ERROR: critical failure", "normal"},
			expected: []string{"ERROR: critical failure"},
		},
		{
			name:     "failed colon",
			lines:    []string{"failed: to connect", "normal"},
			expected: []string{"failed: to connect"},
		},
		{
			name:     "panic",
			lines:    []string{"panic: runtime error", "normal"},
			expected: []string{"panic: runtime error"},
		},
		{
			name:     "exception",
			lines:    []string{"exception: null pointer", "normal"},
			expected: []string{"exception: null pointer"},
		},
		{
			name:     "traceback",
			lines:    []string{"Traceback (most recent call last):", "normal"},
			expected: []string{"Traceback (most recent call last):"},
		},
		{
			name: "multiple errors",
			lines: []string{
				"error: first error",
				"normal line",
				"Error: second error",
				"more normal",
			},
			expected: []string{"error: first error", "Error: second error"},
		},
		{
			name:     "long error truncated",
			lines:    []string{"error: " + strings.Repeat("x", 250)},
			expected: []string{"error: " + strings.Repeat("x", 193) + "..."},
		},
		{
			name: "max 10 errors",
			lines: func() []string {
				var lines []string
				for i := 0; i < 15; i++ {
					lines = append(lines, "error: line")
				}
				return lines
			}(),
			expected: func() []string {
				var errors []string
				for i := 0; i < 10; i++ {
					errors = append(errors, "error: line")
				}
				return errors
			}(),
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			result := detectErrors(tt.lines)
			if len(result) != len(tt.expected) {
				t.Errorf("expected %d errors, got %d", len(tt.expected), len(result))
				return
			}
			for i, exp := range tt.expected {
				if result[i] != exp {
					t.Errorf("error[%d]: expected %q, got %q", i, exp, result[i])
				}
			}
		})
	}
}

func TestParseCodeBlocks(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name     string
		lines    []string
		expected []CodeBlockInfo
	}{
		{
			name:     "no code blocks",
			lines:    []string{"normal line", "another line"},
			expected: nil,
		},
		{
			name: "single code block",
			lines: []string{
				"some text",
				"```go",
				"func main() {}",
				"```",
				"more text",
			},
			expected: []CodeBlockInfo{
				{Language: "go", LineStart: 1, LineEnd: 3},
			},
		},
		{
			name: "code block no language",
			lines: []string{
				"```",
				"some code",
				"```",
			},
			expected: []CodeBlockInfo{
				{Language: "", LineStart: 0, LineEnd: 2},
			},
		},
		{
			name: "multiple code blocks",
			lines: []string{
				"```python",
				"print('hello')",
				"```",
				"text between",
				"```bash",
				"echo hello",
				"```",
			},
			expected: []CodeBlockInfo{
				{Language: "python", LineStart: 0, LineEnd: 2},
				{Language: "bash", LineStart: 4, LineEnd: 6},
			},
		},
		{
			name: "unclosed code block",
			lines: []string{
				"```go",
				"func main() {}",
				"no closing",
			},
			expected: nil, // Unclosed blocks not included
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			result := parseCodeBlocks(tt.lines)
			if len(result) != len(tt.expected) {
				t.Errorf("expected %d blocks, got %d", len(tt.expected), len(result))
				return
			}
			for i, exp := range tt.expected {
				if result[i].Language != exp.Language {
					t.Errorf("block[%d].Language: expected %q, got %q", i, exp.Language, result[i].Language)
				}
				if result[i].LineStart != exp.LineStart {
					t.Errorf("block[%d].LineStart: expected %d, got %d", i, exp.LineStart, result[i].LineStart)
				}
				if result[i].LineEnd != exp.LineEnd {
					t.Errorf("block[%d].LineEnd: expected %d, got %d", i, exp.LineEnd, result[i].LineEnd)
				}
			}
		})
	}
}

func TestExtractFileReferences(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name     string
		lines    []string
		contains []string // Files that should be in the result
	}{
		{
			name:     "no files",
			lines:    []string{"hello world", "foo bar"},
			contains: nil,
		},
		{
			name:     "go file",
			lines:    []string{"editing main.go now"},
			contains: []string{"main.go"},
		},
		{
			name:     "absolute path",
			lines:    []string{"file at /usr/local/bin/app"},
			contains: []string{"/usr/local/bin/app"},
		},
		{
			name:     "relative path",
			lines:    []string{"see ./src/main.go for details"},
			contains: []string{"./src/main.go"},
		},
		{
			name:     "multiple files",
			lines:    []string{"updated config.yaml and script.sh"},
			contains: []string{"config.yaml", "script.sh"},
		},
		{
			name:     "various extensions",
			lines:    []string{"file.py file.js file.ts file.tsx file.jsx file.json file.md"},
			contains: []string{"file.py", "file.js", "file.ts", "file.tsx", "file.jsx", "file.json", "file.md"},
		},
		{
			name:     "quoted paths",
			lines:    []string{`reading "path/to/file.go" now`},
			contains: []string{"path/to/file.go"},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			result := extractFileReferences(tt.lines)
			resultSet := make(map[string]bool)
			for _, f := range result {
				resultSet[f] = true
			}

			for _, expected := range tt.contains {
				if !resultSet[expected] {
					t.Errorf("expected to find %q in results: %v", expected, result)
				}
			}
		})
	}
}

func TestIsLikelyFilePath(t *testing.T) {
	t.Parallel()
	tests := []struct {
		input    string
		expected bool
	}{
		{"main.go", true},
		{"config.yaml", true},
		{"script.sh", true},
		{"/usr/bin/app", true},
		{"./src/main.go", true},
		{"../parent/file.py", true},
		{"hello", false},
		{"foobar", false},
		{"123", false},
		{"file.unknownext", false},
		{"path/to/file.ts", true},
	}

	for _, tt := range tests {
		t.Run(tt.input, func(t *testing.T) {
			t.Parallel()
			result := isLikelyFilePath(tt.input)
			if result != tt.expected {
				t.Errorf("isLikelyFilePath(%q) = %v, expected %v", tt.input, result, tt.expected)
			}
		})
	}
}

func TestTruncateString(t *testing.T) {
	t.Parallel()
	tests := []struct {
		input    string
		max      int
		expected string
	}{
		{"hello", 10, "hello"},
		{"hello world", 5, "he..."},
		{"hello world", 8, "hello..."},
		{"short", 5, "short"},
		{"ab", 5, "ab"},
		{"", 5, ""},
	}

	for _, tt := range tests {
		t.Run(tt.input, func(t *testing.T) {
			t.Parallel()
			result := truncateString(tt.input, tt.max)
			if result != tt.expected {
				t.Errorf("truncateString(%q, %d) = %q, expected %q", tt.input, tt.max, result, tt.expected)
			}
		})
	}
}

// =============================================================================
// PrintAlertsTUI Tests
// =============================================================================

func TestPrintAlertsTUI(t *testing.T) {
	skipSlowRobotShortIntegrationTest(t, "PrintAlertsTUI walks live alert collection and is too expensive for go test -short")

	// Create a config with alerts enabled
	cfg := config.Default()
	cfg.Alerts.Enabled = true

	// Test with empty options - should return successfully
	opts := TUIAlertsOptions{}

	// Capture stdout by using encodeJSON behavior
	// Since PrintAlertsTUI writes to stdout, we test the output structure
	err := PrintAlertsTUI(cfg, opts)
	if err != nil {
		t.Fatalf("PrintAlertsTUI failed: %v", err)
	}
}

func TestPrintAlertsTUIWithFilters(t *testing.T) {
	skipSlowRobotShortIntegrationTest(t, "PrintAlertsTUIWithFilters walks live alert collection and is too expensive for go test -short")

	cfg := config.Default()
	cfg.Alerts.Enabled = true

	// Test with severity filter
	opts := TUIAlertsOptions{
		Severity: "critical",
	}

	err := PrintAlertsTUI(cfg, opts)
	if err != nil {
		t.Fatalf("PrintAlertsTUI with severity filter failed: %v", err)
	}

	// Test with type filter
	opts = TUIAlertsOptions{
		Type: "agent_stuck",
	}

	err = PrintAlertsTUI(cfg, opts)
	if err != nil {
		t.Fatalf("PrintAlertsTUI with type filter failed: %v", err)
	}

	// Test with session filter
	opts = TUIAlertsOptions{
		Session: "test-session",
	}

	err = PrintAlertsTUI(cfg, opts)
	if err != nil {
		t.Fatalf("PrintAlertsTUI with session filter failed: %v", err)
	}
}

func TestPrintAlertsTUINilConfig(t *testing.T) {
	skipSlowRobotShortIntegrationTest(t, "PrintAlertsTUINilConfig walks live alert collection and is too expensive for go test -short")

	// Test with nil config - should use defaults
	opts := TUIAlertsOptions{}

	err := PrintAlertsTUI(nil, opts)
	if err != nil {
		t.Fatalf("PrintAlertsTUI with nil config failed: %v", err)
	}
}

func TestGetAlertsTUIRespectsDisabledAlertsConfig(t *testing.T) {
	tracker := alerts.GetGlobalTracker()
	clearAlertTracker(tracker)
	t.Cleanup(func() { clearAlertTracker(tracker) })
	t.Cleanup(func() {
		alerts.SetGlobalTrackerConfig(alerts.DefaultConfig())
	})

	tracker.AddAlert(alerts.Alert{
		ID:       "disabled-alert",
		Type:     alerts.AlertAgentError,
		Severity: alerts.SeverityWarning,
		Message:  "should be suppressed",
		Session:  "proj",
	})

	cfg := config.Default()
	cfg.Alerts.Enabled = false

	result, err := GetAlertsTUI(cfg, TUIAlertsOptions{})
	if err != nil {
		t.Fatalf("GetAlertsTUI failed: %v", err)
	}
	if result.Count != 0 {
		t.Fatalf("Count = %d, want 0 when alerts are disabled", result.Count)
	}
	if len(result.Alerts) != 0 {
		t.Fatalf("Alerts = %+v, want none when alerts are disabled", result.Alerts)
	}
}

// =============================================================================
// PrintDismissAlert Tests
// =============================================================================

func TestPrintDismissAlertNoID(t *testing.T) {
	opts := DismissAlertOptions{
		AlertID:    "",
		DismissAll: false,
	}

	output, err := captureStdout(t, func() error {
		return PrintDismissAlert(nil, opts)
	})
	var exitErr *ProcessExitError
	if !errors.As(err, &exitErr) || exitErr.ExitCode() != 1 || !exitErr.JSONWritten() {
		t.Fatalf("PrintDismissAlert error = %T %v, want written exit-1 ProcessExitError", err, err)
	}

	var result DismissAlertOutput
	if err := json.Unmarshal([]byte(output), &result); err != nil {
		t.Fatalf("failed to parse output as JSON: %v", err)
	}
	if result.Success {
		t.Fatal("expected success=false when no alert ID provided")
	}
	if result.ErrorCode != ErrCodeInvalidFlag {
		t.Fatalf("expected error_code %s, got %s", ErrCodeInvalidFlag, result.ErrorCode)
	}
}

func TestPrintDismissAlertWithID(t *testing.T) {
	tracker := alerts.GetGlobalTracker()
	clearAlertTracker(tracker)
	t.Cleanup(func() { clearAlertTracker(tracker) })
	tracker.AddAlert(alerts.Alert{
		ID:       "test-alert-123",
		Type:     alerts.AlertAgentError,
		Severity: alerts.SeverityWarning,
		Message:  "test alert",
	})

	opts := DismissAlertOptions{
		AlertID: "test-alert-123",
	}

	err := PrintDismissAlert(nil, opts)
	if err != nil {
		t.Fatalf("PrintDismissAlert failed: %v", err)
	}
}

func TestGetDismissAlertResolvesMatchingAlert(t *testing.T) {
	tracker := alerts.GetGlobalTracker()
	clearAlertTracker(tracker)
	t.Cleanup(func() { clearAlertTracker(tracker) })

	tracker.AddAlert(alerts.Alert{
		ID:       "alert-proj",
		Type:     alerts.AlertAgentError,
		Severity: alerts.SeverityWarning,
		Message:  "needs attention",
		Session:  "proj",
	})
	tracker.AddAlert(alerts.Alert{
		ID:       "alert-other",
		Type:     alerts.AlertAgentError,
		Severity: alerts.SeverityWarning,
		Message:  "leave me alone",
		Session:  "other",
	})

	result, err := GetDismissAlert(nil, DismissAlertOptions{
		AlertID: "alert-proj",
		Session: "proj",
	})
	if err != nil {
		t.Fatalf("GetDismissAlert failed: %v", err)
	}
	if !result.Success || !result.Dismissed {
		t.Fatalf("expected successful dismissal, got %+v", result)
	}
	if result.DismissedCount != 1 {
		t.Fatalf("DismissedCount = %d, want 1", result.DismissedCount)
	}
	if len(result.DismissedIDs) != 1 || result.DismissedIDs[0] != "alert-proj" {
		t.Fatalf("DismissedIDs = %v, want [alert-proj]", result.DismissedIDs)
	}

	active := tracker.GetActive()
	if len(active) != 1 || active[0].ID != "alert-other" {
		t.Fatalf("active alerts after dismissal = %+v, want only alert-other", active)
	}
}

func TestGetDismissAlertRejectsSessionMismatch(t *testing.T) {
	tracker := alerts.GetGlobalTracker()
	clearAlertTracker(tracker)
	t.Cleanup(func() { clearAlertTracker(tracker) })

	tracker.AddAlert(alerts.Alert{
		ID:       "alert-other",
		Type:     alerts.AlertAgentError,
		Severity: alerts.SeverityWarning,
		Message:  "wrong session",
		Session:  "other",
	})

	result, err := GetDismissAlert(nil, DismissAlertOptions{
		AlertID: "alert-other",
		Session: "proj",
	})
	if err != nil {
		t.Fatalf("GetDismissAlert failed: %v", err)
	}
	if result.Success {
		t.Fatalf("expected success=false for session mismatch, got %+v", result)
	}
	if result.ErrorCode != ErrCodeNotFound {
		t.Fatalf("ErrorCode = %q, want %q", result.ErrorCode, ErrCodeNotFound)
	}
}

func TestGetDismissAlertDismissAllBySession(t *testing.T) {
	tracker := alerts.GetGlobalTracker()
	clearAlertTracker(tracker)
	t.Cleanup(func() { clearAlertTracker(tracker) })

	tracker.AddAlert(alerts.Alert{
		ID:       "alert-proj",
		Type:     alerts.AlertAgentError,
		Severity: alerts.SeverityWarning,
		Message:  "dismiss me",
		Session:  "proj",
	})
	tracker.AddAlert(alerts.Alert{
		ID:       "alert-other",
		Type:     alerts.AlertAgentError,
		Severity: alerts.SeverityWarning,
		Message:  "keep me",
		Session:  "other",
	})

	result, err := GetDismissAlert(nil, DismissAlertOptions{
		Session:    "proj",
		DismissAll: true,
	})
	if err != nil {
		t.Fatalf("GetDismissAlert failed: %v", err)
	}
	if !result.Success || !result.Dismissed {
		t.Fatalf("expected dismiss-all success, got %+v", result)
	}
	if result.DismissedCount != 1 {
		t.Fatalf("DismissedCount = %d, want 1", result.DismissedCount)
	}
	if len(result.DismissedIDs) != 1 || result.DismissedIDs[0] != "alert-proj" {
		t.Fatalf("DismissedIDs = %v, want [alert-proj]", result.DismissedIDs)
	}
}

// =============================================================================
// PrintPalette Tests
// =============================================================================

func TestPrintPaletteDefault(t *testing.T) {
	cfg := config.Default()

	opts := PaletteOptions{}

	err := PrintPalette(cfg, opts)
	if err != nil {
		t.Fatalf("PrintPalette failed: %v", err)
	}
}

func TestPrintPaletteWithCategoryFilter(t *testing.T) {
	cfg := config.Default()
	// Add some palette entries
	cfg.Palette = []config.PaletteCmd{
		{Key: "test1", Label: "Test 1", Category: "testing", Prompt: "test prompt"},
		{Key: "test2", Label: "Test 2", Category: "coding", Prompt: "code prompt"},
	}

	opts := PaletteOptions{
		Category: "testing",
	}

	err := PrintPalette(cfg, opts)
	if err != nil {
		t.Fatalf("PrintPalette with category filter failed: %v", err)
	}
}

func TestPrintPaletteWithSearchQuery(t *testing.T) {
	cfg := config.Default()
	cfg.Palette = []config.PaletteCmd{
		{Key: "fix-bugs", Label: "Fix Bugs", Category: "dev", Prompt: "fix bugs"},
		{Key: "write-tests", Label: "Write Tests", Category: "dev", Prompt: "write tests"},
	}

	opts := PaletteOptions{
		SearchQuery: "test",
	}

	err := PrintPalette(cfg, opts)
	if err != nil {
		t.Fatalf("PrintPalette with search query failed: %v", err)
	}
}

func TestPrintPaletteNilConfig(t *testing.T) {
	opts := PaletteOptions{}

	err := PrintPalette(nil, opts)
	if err != nil {
		t.Fatalf("PrintPalette with nil config failed: %v", err)
	}
}

func TestGetPaletteIncludesStateAndRecentUsage(t *testing.T) {
	tmpDir := t.TempDir()
	oldDataHome := os.Getenv("XDG_DATA_HOME")
	if err := os.Setenv("XDG_DATA_HOME", tmpDir); err != nil {
		t.Fatalf("Setenv: %v", err)
	}
	t.Cleanup(func() {
		_ = os.Setenv("XDG_DATA_HOME", oldDataHome)
	})
	if err := history.Clear(); err != nil {
		t.Fatalf("history.Clear: %v", err)
	}

	cfg := config.Default()
	cfg.Palette = []config.PaletteCmd{
		{Key: "fix-bugs", Label: "Fix Bugs", Category: "dev", Prompt: "fix bugs"},
		{Key: "write-tests", Label: "Write Tests", Category: "qa", Prompt: "write tests"},
	}
	cfg.PaletteState = config.PaletteState{
		Favorites: []string{"fix-bugs", "missing"},
		Pinned:    []string{"write-tests", "missing"},
	}

	appendEntry := func(session, template string) {
		t.Helper()
		entry := history.NewEntry(session, []string{"0"}, template, history.SourcePalette)
		entry.Template = template
		entry.SetSuccess()
		if err := history.Append(entry); err != nil {
			t.Fatalf("Append(%s): %v", template, err)
		}
	}
	appendEntry("proj", "fix-bugs")
	appendEntry("proj", "write-tests")
	appendEntry("proj", "fix-bugs")
	appendEntry("other", "write-tests")

	result, err := GetPalette(cfg, PaletteOptions{Session: "proj"})
	if err != nil {
		t.Fatalf("GetPalette failed: %v", err)
	}

	if len(result.Favorites) != 1 || result.Favorites[0] != "fix-bugs" {
		t.Fatalf("Favorites = %v, want [fix-bugs]", result.Favorites)
	}
	if len(result.Pinned) != 1 || result.Pinned[0] != "write-tests" {
		t.Fatalf("Pinned = %v, want [write-tests]", result.Pinned)
	}
	if len(result.Recent) != 2 {
		t.Fatalf("Recent length = %d, want 2", len(result.Recent))
	}
	if result.Recent[0].Key != "fix-bugs" || result.Recent[1].Key != "write-tests" {
		t.Fatalf("Recent keys = %+v, want [fix-bugs write-tests]", result.Recent)
	}
	if len(result.Categories) < 2 || result.Categories[0] != "dev" || result.Categories[1] != "qa" {
		t.Fatalf("Categories = %v, want dev then qa first", result.Categories)
	}

	var fixCmd, testCmd *PaletteCmd
	for i := range result.Commands {
		switch result.Commands[i].Key {
		case "fix-bugs":
			fixCmd = &result.Commands[i]
		case "write-tests":
			testCmd = &result.Commands[i]
		}
	}
	if fixCmd == nil || testCmd == nil {
		t.Fatalf("expected palette commands in output, got %+v", result.Commands)
	}
	if !fixCmd.IsFavorite || fixCmd.UseCount != 2 {
		t.Fatalf("fix-bugs command = %+v, want favorite with use_count=2", *fixCmd)
	}
	if !testCmd.IsPinned || testCmd.UseCount != 1 {
		t.Fatalf("write-tests command = %+v, want pinned with use_count=1", *testCmd)
	}
}

// =============================================================================
// PrintFiles Tests
// =============================================================================

func TestPrintFilesDefaultOptions(t *testing.T) {
	if runIsolatedRobotTest(t) {
		return
	}
	opts := FilesOptions{}

	err := PrintFiles(opts)
	if err != nil {
		t.Fatalf("PrintFiles failed: %v", err)
	}
}

func TestPrintFilesWithTimeWindow(t *testing.T) {
	if !isIsolatedRobotTestChild() {
		t.Parallel()
	}
	windows := []string{"5m", "15m", "1h", "all", "30m"}

	for _, window := range windows {
		t.Run(window, func(t *testing.T) {
			if runIsolatedRobotTest(t) {
				return
			}
			opts := FilesOptions{
				TimeWindow: window,
			}

			err := PrintFiles(opts)
			if err != nil {
				t.Fatalf("PrintFiles with time window %s failed: %v", window, err)
			}
		})
	}
}

func TestPrintFilesWithSession(t *testing.T) {
	opts := FilesOptions{
		Session: "test-session",
	}

	err := PrintFiles(opts)
	if err != nil {
		t.Fatalf("PrintFiles with session filter failed: %v", err)
	}
}

func TestPrintFilesWithLimit(t *testing.T) {
	opts := FilesOptions{
		Limit: 10,
	}

	err := PrintFiles(opts)
	if err != nil {
		t.Fatalf("PrintFiles with limit failed: %v", err)
	}
}

// =============================================================================
// PrintMetrics Tests
// =============================================================================

func TestPrintMetricsDefaultOptions(t *testing.T) {
	opts := MetricsOptions{}

	err := PrintMetrics(opts)
	if err != nil {
		t.Fatalf("PrintMetrics failed: %v", err)
	}
}

func TestPrintMetricsWithPeriod(t *testing.T) {
	periods := []string{"1h", "24h", "7d", "all"}

	for _, period := range periods {
		t.Run(period, func(t *testing.T) {
			opts := MetricsOptions{
				Period: period,
			}

			err := PrintMetrics(opts)
			if err != nil {
				t.Fatalf("PrintMetrics with period %s failed: %v", period, err)
			}
		})
	}
}

// metricsTestSession is a real tmux session with two agent panes (cc and cod)
// running cat, plus the user pane CreateSession made.
type metricsTestSession struct {
	name   string
	claude tmux.Pane
	codex  tmux.Pane
}

func newMetricsTestSession(t *testing.T) metricsTestSession {
	t.Helper()
	testutil.RequireTmuxThrottled(t)
	dir := t.TempDir()
	name := fmt.Sprintf("ntm-metrics-%d", time.Now().UnixNano())
	if err := tmux.CreateSession(name, dir); err != nil {
		t.Fatalf("create session: %v", err)
	}
	t.Cleanup(func() { _ = tmux.DefaultClient.KillSession(name) })
	for i, title := range []string{name + "__cc_1", name + "__cod_2"} {
		paneID, err := tmux.DefaultClient.Run("split-window", "-d", "-t", name, "-c", dir, "-P", "-F", "#{pane_id}", "cat")
		if err != nil {
			t.Fatalf("create agent pane %d: %v", i+1, err)
		}
		if err := tmux.SetPaneTitle(strings.TrimSpace(paneID), title); err != nil {
			t.Fatalf("title agent pane %d: %v", i+1, err)
		}
	}
	panes, err := tmux.GetPanes(name)
	if err != nil {
		t.Fatalf("get panes: %v", err)
	}
	session := metricsTestSession{name: name}
	for _, pane := range panes {
		switch pane.Title {
		case name + "__cc_1":
			session.claude = pane
		case name + "__cod_2":
			session.codex = pane
		}
	}
	if session.claude.ID == "" || session.codex.ID == "" || session.claude.PID <= 0 {
		t.Fatalf("agent panes not found or without a PID: %+v", panes)
	}
	return session
}

// seedMetricsTestLifecycle writes the session monitor's records into the
// analytics event log under home, as the monitor's events.Emit does.
func seedMetricsTestLifecycle(t *testing.T, home string, records ...events.Event) {
	t.Helper()
	path := filepath.Join(home, ".config", "ntm", "analytics", "events.jsonl")
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	var buf strings.Builder
	for _, record := range records {
		line, err := json.Marshal(record)
		if err != nil {
			t.Fatal(err)
		}
		buf.Write(line)
		buf.WriteByte('\n')
	}
	if err := os.WriteFile(path, []byte(buf.String()), 0o600); err != nil {
		t.Fatal(err)
	}
}

func lifecycleRecord(eventType events.EventType, session, paneID string, at time.Time) events.Event {
	return events.Event{
		Timestamp: at,
		Type:      eventType,
		Session:   session,
		Data:      events.ToMap(events.AgentLifecycleData{PaneID: paneID, AgentType: "cc"}),
	}
}

func appendMetricsTestPrompt(t *testing.T, session string, targets []string, success bool, at time.Time) {
	t.Helper()
	entry := history.NewEntry(session, targets, "work on the next bead", history.SourceRobot)
	entry.Timestamp = at
	if success {
		entry.SetSuccess()
	} else {
		entry.SetError(errors.New("1 of 1 target(s) failed"))
	}
	if err := history.Append(entry); err != nil {
		t.Fatalf("append history: %v", err)
	}
}

func runRobotMetrics(t *testing.T, opts MetricsOptions) MetricsOutput {
	t.Helper()
	stdout, err := captureStdout(t, func() error { return PrintMetrics(opts) })
	var out MetricsOutput
	if decodeErr := json.Unmarshal([]byte(stdout), &out); decodeErr != nil {
		t.Fatalf("decode --robot-metrics output: %v (print err %v)\n%s", decodeErr, err, stdout)
	}
	return out
}

func parseMetricsDuration(t *testing.T, label, value string) time.Duration {
	t.Helper()
	d, err := time.ParseDuration(value)
	if err != nil {
		t.Fatalf("%s = %q, not a duration: %v", label, value, err)
	}
	return d
}

// --robot-metrics reported every activity field as 0 for every session. It now
// reads each field from the source ntm already keeps — the prompt history,
// the session monitor's crash/restart records, the agents' own transcripts,
// tmux's session creation time and the pane shell's start time — and the
// period bounds the event counts.
func TestRobotMetricsMeasuresAgentsFromCanonicalSources(t *testing.T) {
	dataHome := t.TempDir()
	home := t.TempDir()
	t.Setenv("XDG_DATA_HOME", dataHome)
	t.Setenv("HOME", home)

	sess := newMetricsTestSession(t)
	realNow := time.Now()
	// Measure three hours into the session's life, so a one-hour period
	// splits events that all happened after the session was created.
	prevNow := metricsNow
	metricsNow = func() time.Time { return realNow.Add(3 * time.Hour) }
	t.Cleanup(func() { metricsNow = prevNow })

	// The claude pane's own transcript reports 150k of a 200k window; the
	// codex pane has none attributable.
	prevProcess, prevCwd, prevPath := transcriptUsageForProcess, transcriptUsageForCwd, paneCurrentPath
	t.Cleanup(func() {
		transcriptUsageForProcess, transcriptUsageForCwd, paneCurrentPath = prevProcess, prevCwd, prevPath
	})
	paneCurrentPath = func(string) (string, bool) { return "", false }
	transcriptUsageForProcess = func(_ string, pid int) (*ntmctx.TranscriptUsage, bool) {
		if pid == sess.claude.PID {
			return &ntmctx.TranscriptUsage{Tokens: 150000, ContextWindow: 200000, Model: "claude-opus-4"}, true
		}
		return nil, false
	}
	transcriptUsageForCwd = func(string, string) (*ntmctx.TranscriptUsage, bool) { return nil, false }

	claudeKey := tmux.PaneTargetKey(sess.claude, false)
	codexKey := tmux.PaneTargetKey(sess.codex, false)
	// Prompt history: canonical keys and a pane ID both resolve.
	appendMetricsTestPrompt(t, sess.name, []string{claudeKey}, true, realNow.Add(time.Hour))                      // 24h only
	appendMetricsTestPrompt(t, sess.name, []string{sess.claude.ID, codexKey}, true, realNow.Add(150*time.Minute)) // both periods
	appendMetricsTestPrompt(t, sess.name, []string{codexKey}, false, realNow.Add(160*time.Minute))                // failed: never counted
	appendMetricsTestPrompt(t, sess.name, []string{claudeKey}, true, realNow.Add(-time.Hour))                     // before the session existed
	appendMetricsTestPrompt(t, "some-other-session", []string{claudeKey}, true, realNow.Add(170*time.Minute))     // another session

	// Session monitor records.
	seedMetricsTestLifecycle(t, home,
		lifecycleRecord(events.EventAgentCrash, sess.name, sess.claude.ID, realNow.Add(time.Hour)),
		lifecycleRecord(events.EventAgentRestart, sess.name, sess.claude.ID, realNow.Add(61*time.Minute)),
		lifecycleRecord(events.EventAgentCrash, sess.name, sess.claude.ID, realNow.Add(150*time.Minute)),
		lifecycleRecord(events.EventAgentRestart, sess.name, sess.claude.ID, realNow.Add(151*time.Minute)),
		lifecycleRecord(events.EventAgentCrash, sess.name, sess.codex.ID, realNow.Add(165*time.Minute)),
		lifecycleRecord(events.EventAgentCrash, sess.name, sess.claude.ID, realNow.Add(-time.Hour)),               // before the session existed
		lifecycleRecord(events.EventAgentRestart, "some-other-session", sess.claude.ID, realNow.Add(2*time.Hour)), // another session
	)

	// Before any session monitor has run, crash and restart counts have no
	// recorder: they are declared, not reported as zero activity.
	unmonitored := runRobotMetrics(t, MetricsOptions{Session: sess.name, Period: "24h"})
	if !unmonitored.Success {
		t.Fatalf("metrics failed: %+v", unmonitored.RobotResponse)
	}
	for _, want := range []string{"agent_stats[].error_count", "agent_stats[].restart_count"} {
		if !containsField(unmonitored.Unmeasured, want) {
			t.Errorf("without a session monitor %s must be declared unmeasured; unmeasured=%v", want, unmonitored.Unmeasured)
		}
	}

	statusPath := filepath.Join(dataHome, "ntm", "manifests", "monitors", sess.name+"-monitor.status.json")
	if err := os.MkdirAll(filepath.Dir(statusPath), 0o700); err != nil {
		t.Fatal(err)
	}
	status := fmt.Sprintf(`{"session":%q,"generation":"g1","pid":0,"state":"stopped"}`, sess.name)
	if err := os.WriteFile(statusPath, []byte(status), 0o600); err != nil {
		t.Fatal(err)
	}

	day := runRobotMetrics(t, MetricsOptions{Session: sess.name, Period: "24h"})
	if !day.Success {
		t.Fatalf("metrics failed: %+v", day.RobotResponse)
	}
	if got, want := sortedStrings(day.Unmeasured), []string{"agent_stats[].avg_response_time_sec", "token_usage.total_cost_usd"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("unmeasured = %v, want only the sourceless fields %v", got, want)
	}

	claude, ok := day.AgentStats[sess.claude.Title]
	if !ok {
		t.Fatalf("no stats for %s: %+v", sess.claude.Title, day.AgentStats)
	}
	codex := day.AgentStats[sess.codex.Title]
	if claude.Type != "claude" || codex.Type != "codex" || claude.Pane != claudeKey || codex.Pane != codexKey {
		t.Errorf("agent identity: claude=%+v codex=%+v", claude, codex)
	}
	if claude.PromptsReceived != 2 || codex.PromptsReceived != 1 || day.SessionStats.TotalPrompts != 2 {
		t.Errorf("24h prompts: claude=%d codex=%d total=%d, want 2/1/2",
			claude.PromptsReceived, codex.PromptsReceived, day.SessionStats.TotalPrompts)
	}
	if claude.ErrorCount != 2 || claude.RestartCount != 2 || codex.ErrorCount != 1 || codex.RestartCount != 0 {
		t.Errorf("24h lifecycle: claude errors=%d restarts=%d, codex errors=%d restarts=%d; want 2/2/1/0",
			claude.ErrorCount, claude.RestartCount, codex.ErrorCount, codex.RestartCount)
	}

	// Readings.
	if claude.TokensUsed != 150000 || day.TokenUsage.TotalTokens != 150000 ||
		day.TokenUsage.ByAgent[sess.claude.Title] != 150000 || day.TokenUsage.ByModel["claude-opus-4"] != 150000 {
		t.Errorf("tokens: agent=%d total=%d by_agent=%v by_model=%v", claude.TokensUsed,
			day.TokenUsage.TotalTokens, day.TokenUsage.ByAgent, day.TokenUsage.ByModel)
	}
	if pct, ok := day.TokenUsage.ContextCurrent[sess.claude.Title]; !ok || pct != 75 {
		t.Errorf("claude context percent = %d (present %v), want 75", pct, ok)
	}
	if _, ok := day.TokenUsage.ContextCurrent[sess.codex.Title]; ok {
		t.Error("codex has no transcript reading, so it must be absent from context_current_percent, not 0")
	}
	if !reflect.DeepEqual(codex.Unmeasured, []string{"tokens_used"}) || len(claude.Unmeasured) != 0 {
		t.Errorf("per-agent unmeasured: claude=%v codex=%v", claude.Unmeasured, codex.Unmeasured)
	}
	sessionAge := parseMetricsDuration(t, "session_duration", day.SessionStats.SessionDuration)
	uptime := parseMetricsDuration(t, "claude uptime", claude.Uptime)
	for label, d := range map[string]time.Duration{"session_duration": sessionAge, "claude uptime": uptime} {
		if d < 3*time.Hour || d > 3*time.Hour+time.Minute {
			t.Errorf("%s = %s, want ~3h (measured three hours after the session began)", label, d)
		}
	}

	// One hour: only the later events count; readings do not change.
	hour := runRobotMetrics(t, MetricsOptions{Session: sess.name, Period: "1h"})
	claude, codex = hour.AgentStats[sess.claude.Title], hour.AgentStats[sess.codex.Title]
	if claude.PromptsReceived != 1 || codex.PromptsReceived != 1 || hour.SessionStats.TotalPrompts != 1 {
		t.Errorf("1h prompts: claude=%d codex=%d total=%d, want 1/1/1",
			claude.PromptsReceived, codex.PromptsReceived, hour.SessionStats.TotalPrompts)
	}
	if claude.ErrorCount != 1 || claude.RestartCount != 1 || codex.ErrorCount != 1 {
		t.Errorf("1h lifecycle: claude errors=%d restarts=%d, codex errors=%d; want 1/1/1",
			claude.ErrorCount, claude.RestartCount, codex.ErrorCount)
	}
	if claude.TokensUsed != 150000 || hour.TokenUsage.ContextCurrent[sess.claude.Title] != 75 {
		t.Errorf("readings must not be period-filtered: tokens=%d pct=%d", claude.TokensUsed, hour.TokenUsage.ContextCurrent[sess.claude.Title])
	}

	// All time still stops at the session's creation.
	all := runRobotMetrics(t, MetricsOptions{Session: sess.name, Period: "all"})
	claude = all.AgentStats[sess.claude.Title]
	if claude.PromptsReceived != 2 || claude.ErrorCount != 2 || all.SessionStats.TotalPrompts != 2 {
		t.Errorf("all-time: prompts=%d errors=%d total=%d, want 2/2/2 (a previous same-named session's records excluded)",
			claude.PromptsReceived, claude.ErrorCount, all.SessionStats.TotalPrompts)
	}
}

// A period that is not a duration is a flag error, not a silently echoed
// label over unfiltered numbers.
func TestRobotMetricsRejectsInvalidPeriod(t *testing.T) {
	out := runRobotMetrics(t, MetricsOptions{Period: "fortnight"})
	if out.Success || out.ErrorCode != ErrCodeInvalidFlag {
		t.Fatalf("invalid period: success=%v code=%q, want INVALID_FLAG", out.Success, out.ErrorCode)
	}
	if out.Period != "fortnight" || out.AgentStats == nil || out.TokenUsage.ByAgent == nil {
		t.Fatalf("error envelope must keep the period and non-null maps: %+v", out)
	}
}

// Orchestrator sends reach the prompt history, so --robot-metrics counts the
// prompts an agent received through --robot-send.
func TestRobotSendIsCountedByRobotMetrics(t *testing.T) {
	t.Setenv("XDG_DATA_HOME", t.TempDir())
	t.Setenv("HOME", t.TempDir())
	sess := newMetricsTestSession(t)

	sent, err := GetSend(SendOptions{Session: sess.name, Message: "status report please", Pane: sess.claude.ID})
	if err != nil {
		t.Fatalf("GetSend: %v", err)
	}
	if !sent.Success {
		t.Fatalf("send failed: %+v", sent)
	}

	entries, err := history.ReadForSession(sess.name)
	if err != nil {
		t.Fatalf("read history: %v", err)
	}
	if len(entries) != 1 {
		t.Fatalf("history entries = %d, want the one robot send: %+v", len(entries), entries)
	}
	entry := entries[0]
	if entry.Source != history.SourceRobot || !entry.Success || entry.Prompt != "status report please" ||
		!reflect.DeepEqual(entry.Targets, sent.Targets) || !reflect.DeepEqual(entry.AgentTypes, []string{"cc"}) {
		t.Fatalf("history entry = %+v (send targets %v)", entry, sent.Targets)
	}

	out := runRobotMetrics(t, MetricsOptions{Session: sess.name, Period: "1h"})
	if got := out.AgentStats[sess.claude.Title].PromptsReceived; got != 1 {
		t.Errorf("claude prompts_received = %d, want 1", got)
	}
	if got := out.AgentStats[sess.codex.Title].PromptsReceived; got != 0 {
		t.Errorf("codex prompts_received = %d, want 0", got)
	}
	if out.SessionStats.TotalPrompts != 1 {
		t.Errorf("total_prompts = %d, want 1", out.SessionStats.TotalPrompts)
	}
}

// A robot send under a redaction mode never persists the secret it redacted.
func TestRobotSendHistoryRedactsUnderSendRedaction(t *testing.T) {
	t.Setenv("XDG_DATA_HOME", t.TempDir())
	t.Setenv("HOME", t.TempDir())
	sess := newMetricsTestSession(t)

	secret := "ghp_" + strings.Repeat("a1B2c3D4e5", 4)
	sent, err := GetSend(SendOptions{
		Session:   sess.name,
		Message:   "use token " + secret,
		Pane:      sess.claude.ID,
		Redaction: redaction.Config{Mode: redaction.ModeWarn},
	})
	if err != nil {
		t.Fatalf("GetSend: %v", err)
	}
	if !sent.Success {
		t.Fatalf("send failed: %+v", sent)
	}
	entries, err := history.ReadForSession(sess.name)
	if err != nil || len(entries) != 1 {
		t.Fatalf("history = %+v, %v; want one entry", entries, err)
	}
	if strings.Contains(entries[0].Prompt, secret) {
		t.Fatalf("history persisted the secret: %q", entries[0].Prompt)
	}
}

func sortedStrings(in []string) []string {
	out := append([]string(nil), in...)
	sort.Strings(out)
	return out
}

// =============================================================================
// Output Structure Tests
// =============================================================================

func TestTUIAlertsOutputStructure(t *testing.T) {
	t.Parallel()
	output := TUIAlertsOutput{
		RobotResponse: NewRobotResponse(true),
		Session:       "test",
		Count:         2,
		Alerts: []TUIAlertInfo{
			{
				ID:          "alert-1",
				Type:        "agent_stuck",
				Severity:    "warning",
				Session:     "test",
				Message:     "Agent stuck",
				CreatedAt:   time.Now().Format(time.RFC3339),
				AgeSeconds:  60,
				Dismissible: true,
			},
		},
	}

	// Verify JSON marshaling works
	data, err := json.Marshal(output)
	if err != nil {
		t.Fatalf("failed to marshal TUIAlertsOutput: %v", err)
	}

	// Verify required fields are present
	var parsed map[string]interface{}
	if err := json.Unmarshal(data, &parsed); err != nil {
		t.Fatalf("failed to unmarshal: %v", err)
	}

	requiredFields := []string{"success", "timestamp", "count", "alerts"}
	for _, field := range requiredFields {
		if _, ok := parsed[field]; !ok {
			t.Errorf("missing required field: %s", field)
		}
	}
}

func TestFilesOutputStructure(t *testing.T) {
	t.Parallel()
	output := FilesOutput{
		RobotResponse: NewRobotResponse(true),
		Session:       "test",
		TimeWindow:    "15m",
		Count:         1,
		Changes: []FileChangeRecord{
			{
				Timestamp: time.Now().Format(time.RFC3339),
				Path:      "main.go",
				Operation: "modify",
				Agents:    []string{"claude"},
				Session:   "test",
			},
		},
		Summary: FileChangesSummary{
			TotalChanges: 1,
			UniqueFiles:  1,
			ByAgent:      map[string]int{"claude": 1},
			ByOperation:  map[string]int{"modify": 1},
		},
	}

	data, err := json.Marshal(output)
	if err != nil {
		t.Fatalf("failed to marshal FilesOutput: %v", err)
	}

	var parsed map[string]interface{}
	if err := json.Unmarshal(data, &parsed); err != nil {
		t.Fatalf("failed to unmarshal: %v", err)
	}

	requiredFields := []string{"success", "timestamp", "time_window", "count", "changes", "summary"}
	for _, field := range requiredFields {
		if _, ok := parsed[field]; !ok {
			t.Errorf("missing required field: %s", field)
		}
	}
}

func TestBeadsListOutputStructure(t *testing.T) {
	t.Parallel()
	output := BeadsListOutput{
		RobotResponse: NewRobotResponse(true),
		Beads: []BeadListItem{
			{
				ID:       "ntm-abc123",
				Title:    "Test bead",
				Status:   "open",
				Priority: "P2",
				Type:     "task",
				IsReady:  true,
			},
		},
		Total:    1,
		Filtered: 1,
		Summary: BeadsListSummary{
			Open:       1,
			InProgress: 0,
			Blocked:    0,
			Closed:     0,
			Ready:      1,
		},
	}

	data, err := json.Marshal(output)
	if err != nil {
		t.Fatalf("failed to marshal BeadsListOutput: %v", err)
	}

	var parsed map[string]interface{}
	if err := json.Unmarshal(data, &parsed); err != nil {
		t.Fatalf("failed to unmarshal: %v", err)
	}

	requiredFields := []string{"success", "timestamp", "beads", "total", "filtered", "summary"}
	for _, field := range requiredFields {
		if _, ok := parsed[field]; !ok {
			t.Errorf("missing required field: %s", field)
		}
	}
}

// =============================================================================
// BeadsListOptions Tests
// =============================================================================

func TestBeadsListOptionsDefaults(t *testing.T) {
	t.Parallel()
	opts := BeadsListOptions{}

	// Verify default values
	if opts.Limit != 0 {
		t.Errorf("expected default limit 0, got %d", opts.Limit)
	}
	if opts.Status != "" {
		t.Errorf("expected empty default status, got %q", opts.Status)
	}
}

// =============================================================================
// FormatTimestamp Tests (used throughout tui_parity.go)
// =============================================================================

func TestFormatTimestampConsistency(t *testing.T) {
	t.Parallel()
	now := time.Now()
	formatted := FormatTimestamp(now)

	// Verify it's RFC3339 format
	parsed, err := time.Parse(time.RFC3339, formatted)
	if err != nil {
		t.Fatalf("FormatTimestamp output not RFC3339: %v", err)
	}

	// Verify it round-trips reasonably (within a second due to precision)
	diff := now.Sub(parsed)
	if diff < -time.Second || diff > time.Second {
		t.Errorf("timestamp round-trip error: %v", diff)
	}
}

// =============================================================================
// Integration-style Tests
// =============================================================================

func TestAlertInfoFromRealAlert(t *testing.T) {
	t.Parallel()
	// Test that TUIAlertInfo can be properly created from alerts.Alert
	now := time.Now()
	alertCreatedAt := now.Add(-2 * time.Minute)
	alert := alerts.Alert{
		ID:         "alert-demo",
		Type:       alerts.AlertAgentError,
		Severity:   alerts.SeverityCritical,
		Session:    "alpha",
		Pane:       "%1",
		Message:    "agent crashed repeatedly",
		CreatedAt:  alertCreatedAt,
		LastSeenAt: now,
		Count:      3,
	}

	info := TUIAlertInfo{
		ID:          alert.ID,
		Type:        string(alert.Type),
		Severity:    string(alert.Severity),
		Session:     alert.Session,
		Pane:        alert.Pane,
		Message:     alert.Message,
		CreatedAt:   FormatTimestamp(alert.CreatedAt),
		AgeSeconds:  int(now.Sub(alert.CreatedAt).Seconds()),
		Dismissible: true,
	}

	// Verify the info is valid
	if info.ID == "" {
		t.Error("alert ID should not be empty")
	}
	if info.Type == "" {
		t.Error("alert type should not be empty")
	}
	if info.Severity != string(alerts.SeverityCritical) {
		t.Errorf("severity = %q, want %q", info.Severity, alerts.SeverityCritical)
	}
	if info.Session != "alpha" {
		t.Errorf("session = %q, want %q", info.Session, "alpha")
	}
	if info.Pane != "%1" {
		t.Errorf("pane = %q, want %q", info.Pane, "%1")
	}
	if info.Message != alert.Message {
		t.Errorf("message = %q, want %q", info.Message, alert.Message)
	}
	if info.AgeSeconds < 119 || info.AgeSeconds > 121 {
		t.Errorf("age_seconds = %d, want about 120", info.AgeSeconds)
	}
	if !info.Dismissible {
		t.Error("dismissible = false, want true")
	}
}

// =============================================================================
// PrintInspectPane Tests
// =============================================================================

func TestPrintInspectPaneDefaultOptions(t *testing.T) {
	opts := InspectPaneOptions{
		Session: "nonexistent-session-12345",
	}

	// This should return an error since the session doesn't exist
	err := PrintInspectPane(opts)
	if err == nil {
		t.Log("PrintInspectPane succeeded (tmux session might exist)")
	}
	// We're mainly testing that it doesn't panic
}

func TestPrintInspectPaneWithOptions(t *testing.T) {
	opts := InspectPaneOptions{
		Session:     "test-session",
		PaneIndex:   0,
		Lines:       50,
		IncludeCode: true,
	}

	// This tests that the function handles all options without crashing
	_ = PrintInspectPane(opts)
}

func TestInspectPaneOutputStructure(t *testing.T) {
	t.Parallel()
	output := InspectPaneOutput{
		RobotResponse: NewRobotResponse(true),
		Session:       "test",
		PaneIndex:     0,
		PaneID:        "%1",
		Agent: InspectPaneAgent{
			Type:  "claude",
			Title: "claude_0",
			State: "idle",
		},
		Output: InspectPaneOutput_{
			Lines:      2,
			Characters: 14,
			LastLines:  []string{"line 1", "line 2"},
			CodeBlocks: []CodeBlockInfo{},
		},
		Context: InspectPaneContext{
			PendingMail: 0,
			RecentFiles: []string{},
		},
	}

	data, err := json.Marshal(output)
	if err != nil {
		t.Fatalf("failed to marshal InspectPaneOutput: %v", err)
	}

	var parsed map[string]interface{}
	if err := json.Unmarshal(data, &parsed); err != nil {
		t.Fatalf("failed to unmarshal: %v", err)
	}

	requiredFields := []string{"success", "timestamp", "session", "pane_index", "agent", "output"}
	for _, field := range requiredFields {
		if _, ok := parsed[field]; !ok {
			t.Errorf("missing required field: %s", field)
		}
	}
}

func TestGetInspectPaneExplicitPaneIDDoesNotFallbackToPaneZero(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("shell fake tmux requires POSIX sh")
	}
	root := t.TempDir()
	fakeTmux := filepath.Join(root, "tmux")
	script := `#!/bin/sh
case "$1" in
  has-session) exit 0 ;;
  list-panes)
    echo '%0_NTM_SEP_0_NTM_SEP_proj__user_0_NTM_SEP_bash_NTM_SEP_120_NTM_SEP_40_NTM_SEP_1_NTM_SEP_100_NTM_SEP_0_NTM_SEP__NTM_SEP__NTM_SEP__NTM_SEP_0'
    echo '%1_NTM_SEP_1_NTM_SEP_proj__cc_1_NTM_SEP_claude_NTM_SEP_120_NTM_SEP_40_NTM_SEP_0_NTM_SEP_101_NTM_SEP_0_NTM_SEP_cc_NTM_SEP__NTM_SEP__NTM_SEP_0'
    echo '%5_NTM_SEP_1_NTM_SEP_proj__cod_1_NTM_SEP_codex_NTM_SEP_120_NTM_SEP_40_NTM_SEP_0_NTM_SEP_105_NTM_SEP_1_NTM_SEP_cod_NTM_SEP__NTM_SEP__NTM_SEP_0'
    ;;
  capture-pane)
    printf 'captured from %s\n' "$*"
    ;;
esac
`
	if err := os.WriteFile(fakeTmux, []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("NTM_TMUX_BINARY", fakeTmux)

	gotID, err := GetInspectPane(InspectPaneOptions{Session: "proj", PaneID: "%5", PaneIndex: 0, Lines: 10})
	if err != nil {
		t.Fatalf("GetInspectPane(%%5): %v", err)
	}
	if !gotID.Success || gotID.PaneID != "%5" || gotID.PaneIndex != 1 {
		t.Fatalf("GetInspectPane(%%5) = success:%v id:%q idx:%d, want %%5 idx 1", gotID.Success, gotID.PaneID, gotID.PaneIndex)
	}

	gotWP, err := GetInspectPane(InspectPaneOptions{Session: "proj", PaneID: "1.1", PaneIndex: 0, Lines: 10})
	if err != nil {
		t.Fatalf("GetInspectPane(1.1): %v", err)
	}
	if !gotWP.Success || gotWP.PaneID != "%5" {
		t.Fatalf("GetInspectPane(1.1) = success:%v id:%q, want %%5", gotWP.Success, gotWP.PaneID)
	}

	gotMissing, err := GetInspectPane(InspectPaneOptions{Session: "proj", PaneID: "%999", PaneIndex: 0, Lines: 10})
	if err != nil {
		t.Fatalf("GetInspectPane(%%999): %v", err)
	}
	if gotMissing.Success || gotMissing.ErrorCode != ErrCodePaneNotFound {
		t.Fatalf("GetInspectPane(%%999) = success:%v code:%q id:%q, want PANE_NOT_FOUND", gotMissing.Success, gotMissing.ErrorCode, gotMissing.PaneID)
	}
	if !strings.Contains(gotMissing.Hint, "1.1 (%5)") {
		t.Fatalf("expected topology-aware pane target hint, got %q", gotMissing.Hint)
	}

	gotAmbig, err := GetInspectPane(InspectPaneOptions{Session: "proj", PaneIndex: 1, Lines: 10})
	if err != nil {
		t.Fatalf("GetInspectPane(ambiguous 1): %v", err)
	}
	if gotAmbig.Success || gotAmbig.ErrorCode != ErrCodeInvalidFlag {
		t.Fatalf("GetInspectPane(ambiguous 1) = success:%v code:%q, want INVALID_FLAG", gotAmbig.Success, gotAmbig.ErrorCode)
	}
}

func TestInspectSessionOutputStructure(t *testing.T) {
	t.Parallel()
	output := InspectSessionOutput{
		RobotResponse: NewRobotResponse(true),
		SchemaID:      defaultRobotSchemaID("inspect-session"),
		SchemaVersion: inspectSessionSchemaVersion,
		Session:       "alpha",
		Diagnostics: []InspectDiagnosticSection{
			{
				Kind:    "projection",
				Summary: "Session projection fresh",
				Entries: []InspectDiagnosticEntry{{Code: "projection_freshness", Summary: "Session projection is fresh"}},
			},
		},
		Detail: InspectSessionDetail{
			Name:       "alpha",
			Attached:   true,
			AgentCount: 1,
			Health:     InspectHealth{Status: "healthy"},
			Projection: InspectProjectionInfo{Fresh: true},
			Agents: []InspectAgentDetail{
				{
					ID:         "alpha:%1",
					Session:    "alpha",
					Pane:       "%1",
					Type:       "claude",
					State:      "idle",
					Health:     InspectHealth{Status: "healthy"},
					Projection: InspectProjectionInfo{Fresh: true},
				},
			},
		},
	}

	data, err := json.Marshal(output)
	if err != nil {
		t.Fatalf("failed to marshal InspectSessionOutput: %v", err)
	}

	var parsed map[string]interface{}
	if err := json.Unmarshal(data, &parsed); err != nil {
		t.Fatalf("failed to unmarshal InspectSessionOutput: %v", err)
	}

	requiredFields := []string{"success", "timestamp", "schema_id", "schema_version", "session", "detail", "diagnostics"}
	for _, field := range requiredFields {
		if _, ok := parsed[field]; !ok {
			t.Errorf("missing required field: %s", field)
		}
	}
}

func TestInspectAgentOutputStructure(t *testing.T) {
	t.Parallel()
	output := InspectAgentOutput{
		RobotResponse: NewRobotResponse(true),
		SchemaID:      defaultRobotSchemaID("inspect-agent"),
		SchemaVersion: inspectAgentSchemaVersion,
		AgentID:       "alpha:%1",
		Diagnostics: []InspectDiagnosticSection{
			{
				Kind:    "agent_state",
				Summary: "Agent projected state",
				Entries: []InspectDiagnosticEntry{{Code: "agent_state", Summary: "Agent alpha:%1 is idle"}},
			},
		},
		Detail: InspectAgentDetail{
			ID:         "alpha:%1",
			Session:    "alpha",
			Pane:       "%1",
			Type:       "claude",
			State:      "idle",
			Health:     InspectHealth{Status: "healthy"},
			Projection: InspectProjectionInfo{Fresh: true},
		},
	}

	data, err := json.Marshal(output)
	if err != nil {
		t.Fatalf("failed to marshal InspectAgentOutput: %v", err)
	}

	var parsed map[string]interface{}
	if err := json.Unmarshal(data, &parsed); err != nil {
		t.Fatalf("failed to unmarshal InspectAgentOutput: %v", err)
	}

	requiredFields := []string{"success", "timestamp", "schema_id", "schema_version", "agent_id", "detail", "diagnostics"}
	for _, field := range requiredFields {
		if _, ok := parsed[field]; !ok {
			t.Errorf("missing required field: %s", field)
		}
	}
}

func TestGetInspectSessionUsesProjectionStore(t *testing.T) {
	t.Parallel()
	tmpDir := t.TempDir()
	store := openFastRobotStateStore(t, filepath.Join(tmpDir, "state.db"))

	t.Cleanup(func() {
		_ = store.Close()
	})

	now := time.Now().UTC()
	staleAfter := now.Add(time.Hour)
	if err := store.UpsertRuntimeSession(&state.RuntimeSession{
		Name:         "alpha",
		Label:        "frontend",
		ProjectPath:  "/data/projects/ntm",
		Attached:     true,
		WindowCount:  1,
		PaneCount:    2,
		AgentCount:   1,
		ActiveAgents: 1,
		HealthStatus: state.HealthStatusHealthy,
		CollectedAt:  now,
		StaleAfter:   staleAfter,
	}); err != nil {
		t.Fatalf("UpsertRuntimeSession: %v", err)
	}
	if err := store.UpsertRuntimeAgent(&state.RuntimeAgent{
		ID:               "alpha:%1",
		SessionName:      "alpha",
		Pane:             "%1",
		AgentType:        "claude",
		Variant:          "opus",
		TypeConfidence:   0.9,
		TypeMethod:       "process",
		State:            state.AgentStateBusy,
		StateReason:      "working",
		LastOutputAgeSec: 4,
		OutputTailLines:  12,
		CurrentBead:      "bd-j9jo3.6.4",
		PendingMail:      2,
		AgentMailName:    "BlueLake",
		HealthStatus:     state.HealthStatusHealthy,
		CollectedAt:      now,
		StaleAfter:       staleAfter,
	}); err != nil {
		t.Fatalf("UpsertRuntimeAgent: %v", err)
	}
	if err := store.UpsertSourceHealth(&state.SourceHealth{
		SourceName:  "tmux",
		Available:   true,
		Healthy:     false,
		Reason:      "socket refresh lagging",
		LastCheckAt: now,
	}); err != nil {
		t.Fatalf("UpsertSourceHealth(tmux): %v", err)
	}

	output, err := GetInspectSession(InspectSessionOptions{Session: "alpha", Store: store})
	if err != nil {
		t.Fatalf("GetInspectSession: %v", err)
	}
	if !output.Success {
		t.Fatalf("GetInspectSession failed: %+v", output.RobotResponse)
	}
	if output.SchemaID != defaultRobotSchemaID("inspect-session") {
		t.Fatalf("SchemaID = %q, want %q", output.SchemaID, defaultRobotSchemaID("inspect-session"))
	}
	if output.Detail.Name != "alpha" || output.Detail.Label != "frontend" {
		t.Fatalf("Detail = %+v", output.Detail)
	}
	if len(output.Detail.Agents) != 1 {
		t.Fatalf("Detail.Agents = %+v", output.Detail.Agents)
	}
	if output.Detail.Agents[0].ID != "alpha:%1" || output.Detail.Agents[0].CurrentBead != "bd-j9jo3.6.4" {
		t.Fatalf("Agent detail = %+v", output.Detail.Agents[0])
	}
	if diagnosticSectionByKind(output.Diagnostics, "projection") == nil {
		t.Fatalf("Diagnostics = %+v, want projection section", output.Diagnostics)
	}
	sourceSection := diagnosticSectionByKind(output.Diagnostics, "source_health")
	if sourceSection == nil || len(sourceSection.Entries) != 1 || sourceSection.Entries[0].Source != "tmux" {
		t.Fatalf("Diagnostics source health = %+v", output.Diagnostics)
	}
}

func TestGetInspectAgentUsesProjectionStore(t *testing.T) {
	t.Parallel()
	tmpDir := t.TempDir()
	store := openFastRobotStateStore(t, filepath.Join(tmpDir, "state.db"))

	t.Cleanup(func() {
		_ = store.Close()
	})

	now := time.Now().UTC()
	staleAfter := now.Add(time.Hour)
	if err := store.UpsertRuntimeSession(&state.RuntimeSession{
		Name:         "alpha",
		Attached:     true,
		WindowCount:  1,
		PaneCount:    2,
		AgentCount:   1,
		IdleAgents:   1,
		HealthStatus: state.HealthStatusHealthy,
		CollectedAt:  now,
		StaleAfter:   staleAfter,
	}); err != nil {
		t.Fatalf("UpsertRuntimeSession: %v", err)
	}
	if err := store.UpsertRuntimeAgent(&state.RuntimeAgent{
		ID:              "alpha:%2",
		SessionName:     "alpha",
		Pane:            "%2",
		AgentType:       "codex",
		TypeConfidence:  0.8,
		TypeMethod:      "title",
		State:           state.AgentStateIdle,
		OutputTailLines: 24,
		PendingMail:     1,
		HealthStatus:    state.HealthStatusWarning,
		HealthReason:    "waiting for prompt",
		CollectedAt:     now,
		StaleAfter:      staleAfter,
	}); err != nil {
		t.Fatalf("UpsertRuntimeAgent: %v", err)
	}
	if err := store.UpsertSourceHealth(&state.SourceHealth{
		SourceName:  "tmux",
		Available:   true,
		Healthy:     true,
		LastCheckAt: now,
	}); err != nil {
		t.Fatalf("UpsertSourceHealth(tmux): %v", err)
	}

	output, err := GetInspectAgent(InspectAgentOptions{AgentID: "alpha:%2", Store: store})
	if err != nil {
		t.Fatalf("GetInspectAgent: %v", err)
	}
	if !output.Success {
		t.Fatalf("GetInspectAgent failed: %+v", output.RobotResponse)
	}
	if output.SchemaID != defaultRobotSchemaID("inspect-agent") {
		t.Fatalf("SchemaID = %q, want %q", output.SchemaID, defaultRobotSchemaID("inspect-agent"))
	}
	if output.Detail.ID != "alpha:%2" || output.Detail.Type != "codex" || output.Detail.Health.Status != "warning" {
		t.Fatalf("Detail = %+v", output.Detail)
	}
	agentSection := diagnosticSectionByKind(output.Diagnostics, "agent_state")
	if agentSection == nil || len(agentSection.Entries) < 2 {
		t.Fatalf("Diagnostics = %+v, want agent_state section with bounded output entry", output.Diagnostics)
	}
}

func TestInspectWorkOutputStructure(t *testing.T) {
	t.Parallel()
	output := InspectWorkOutput{
		RobotResponse: NewRobotResponse(true),
		SchemaID:      defaultRobotSchemaID("inspect-work"),
		SchemaVersion: inspectWorkSchemaVersion,
		BeadID:        "bd-j9jo3.6.6",
		Diagnostics: []InspectDiagnosticSection{
			{
				Kind:    "work_state",
				Summary: "Work queue evidence",
				Entries: []InspectDiagnosticEntry{{Code: "queue_state", Summary: "Work is ready"}},
			},
		},
		Detail: InspectWorkDetail{
			ID:         "bd-j9jo3.6.6",
			Title:      "Targeted inspect surfaces",
			Status:     "open",
			Queue:      "ready",
			Priority:   1,
			Labels:     []string{"robot-redesign"},
			Health:     InspectHealth{Status: "healthy"},
			Projection: InspectProjectionInfo{Fresh: true},
		},
	}

	data, err := json.Marshal(output)
	if err != nil {
		t.Fatalf("failed to marshal InspectWorkOutput: %v", err)
	}

	var parsed map[string]interface{}
	if err := json.Unmarshal(data, &parsed); err != nil {
		t.Fatalf("failed to unmarshal InspectWorkOutput: %v", err)
	}

	requiredFields := []string{"success", "timestamp", "schema_id", "schema_version", "bead_id", "detail", "diagnostics"}
	for _, field := range requiredFields {
		if _, ok := parsed[field]; !ok {
			t.Errorf("missing required field: %s", field)
		}
	}
}

func TestInspectCoordinationOutputStructure(t *testing.T) {
	t.Parallel()
	output := InspectCoordinationOutput{
		RobotResponse: NewRobotResponse(true),
		SchemaID:      defaultRobotSchemaID("inspect-coordination"),
		SchemaVersion: inspectCoordinationSchemaVersion,
		AgentName:     "BlueLake",
		Diagnostics: []InspectDiagnosticSection{
			{
				Kind:    "coordination_problems",
				Summary: "Coordination evidence",
				Entries: []InspectDiagnosticEntry{{Code: "urgent_mail", Summary: "1 urgent message"}},
			},
		},
		Detail: InspectCoordinationDetail{
			AgentName:        "BlueLake",
			Mail:             adapters.AgentMailStats{Unread: 2, Pending: 1, Urgent: 1},
			RelatedIncidents: []string{"inc-demo"},
			Problems:         []adapters.CoordinationProblem{{Kind: "urgent_mail", Severity: "error", Summary: "1 urgent message"}},
			Health:           InspectHealth{Status: "critical"},
			Projection:       InspectProjectionInfo{Fresh: true},
		},
	}

	data, err := json.Marshal(output)
	if err != nil {
		t.Fatalf("failed to marshal InspectCoordinationOutput: %v", err)
	}

	var parsed map[string]interface{}
	if err := json.Unmarshal(data, &parsed); err != nil {
		t.Fatalf("failed to unmarshal InspectCoordinationOutput: %v", err)
	}

	requiredFields := []string{"success", "timestamp", "schema_id", "schema_version", "agent_name", "detail", "diagnostics"}
	for _, field := range requiredFields {
		if _, ok := parsed[field]; !ok {
			t.Errorf("missing required field: %s", field)
		}
	}
}

func TestInspectQuotaOutputStructure(t *testing.T) {
	t.Parallel()
	output := InspectQuotaOutput{
		RobotResponse: NewRobotResponse(true),
		SchemaID:      defaultRobotSchemaID("inspect-quota"),
		SchemaVersion: inspectQuotaSchemaVersion,
		QuotaID:       "claude/default",
		Diagnostics: []InspectDiagnosticSection{
			{
				Kind:    "quota_state",
				Summary: "Quota evidence",
				Entries: []InspectDiagnosticEntry{{Code: "quota_status", Summary: "Quota warning"}},
			},
		},
		Detail: InspectQuotaDetail{
			ID:         "claude/default",
			Provider:   "claude",
			Account:    "default",
			Status:     "warning",
			ReasonCode: adapters.ReasonQuotaWarningTokens,
			Health:     InspectHealth{Status: "warning"},
			Projection: InspectProjectionInfo{Fresh: true},
		},
	}

	data, err := json.Marshal(output)
	if err != nil {
		t.Fatalf("failed to marshal InspectQuotaOutput: %v", err)
	}

	var parsed map[string]interface{}
	if err := json.Unmarshal(data, &parsed); err != nil {
		t.Fatalf("failed to unmarshal InspectQuotaOutput: %v", err)
	}

	requiredFields := []string{"success", "timestamp", "schema_id", "schema_version", "quota_id", "detail", "diagnostics"}
	for _, field := range requiredFields {
		if _, ok := parsed[field]; !ok {
			t.Errorf("missing required field: %s", field)
		}
	}
}

func TestInspectIncidentOutputStructure(t *testing.T) {
	t.Parallel()
	output := InspectIncidentOutput{
		RobotResponse: NewRobotResponse(true),
		SchemaID:      defaultRobotSchemaID("inspect-incident"),
		SchemaVersion: inspectIncidentSchemaVersion,
		IncidentID:    "inc-demo",
		Diagnostics: []InspectDiagnosticSection{
			{
				Kind:    "incident_evidence",
				Summary: "Incident evidence",
				Entries: []InspectDiagnosticEntry{{Code: "incident_state", Summary: "Incident open"}},
			},
		},
		Detail: InspectIncidentDetail{
			ID:           "inc-demo",
			Fingerprint:  "incident:fingerprint",
			Title:        "Reservation conflict",
			Status:       "open",
			Severity:     "error",
			SessionNames: []string{"alpha"},
			AgentIDs:     []string{"BlueLake"},
			StartedAt:    time.Now().UTC().Format(time.RFC3339),
			LastEventAt:  time.Now().UTC().Format(time.RFC3339),
			Health:       InspectHealth{Status: "critical"},
		},
	}

	data, err := json.Marshal(output)
	if err != nil {
		t.Fatalf("failed to marshal InspectIncidentOutput: %v", err)
	}

	var parsed map[string]interface{}
	if err := json.Unmarshal(data, &parsed); err != nil {
		t.Fatalf("failed to unmarshal InspectIncidentOutput: %v", err)
	}

	requiredFields := []string{"success", "timestamp", "schema_id", "schema_version", "incident_id", "detail", "diagnostics"}
	for _, field := range requiredFields {
		if _, ok := parsed[field]; !ok {
			t.Errorf("missing required field: %s", field)
		}
	}
}

func TestGetInspectWorkUsesVerifiedProjectAndExactBead(t *testing.T) {
	first, second, missing := t.TempDir(), t.TempDir(), t.TempDir()
	store := newProjectionTestStore(t)
	writeTracker := func(project, records string) {
		t.Helper()
		dir := filepath.Join(project, ".beads")
		if err := os.Mkdir(dir, 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "issues.jsonl"), []byte(records), 0600); err != nil {
			t.Fatal(err)
		}
	}
	writeTracker(first, `{"id":"shared","title":"First project","status":"open","priority":1,"issue_type":"task","labels":["inspect","first"],"dependencies":[{"depends_on_id":"a","type":"blocks"},{"depends_on_id":"b","type":"blocks"}]}
{"id":"ready","title":"Verified ready","status":"open","priority":2}
{"id":"unqueued","title":"Outside ready results","status":"open","priority":2}
`)
	writeTracker(second, `{"id":"shared","title":"Second project","status":"in_progress","assignee":"GreenLake","priority":3,"updated_at":"2026-03-12T10:00:00Z","labels":["second"]}
{"id":"closed","title":"Already finished","status":"closed"}
`)
	now := time.Now().UTC()
	if err := store.UpsertRuntimeWork(&state.RuntimeWork{
		BeadID: "shared", Title: "Foreign global row", Status: "in_progress", Assignee: "WrongAgent",
		CollectedAt: now, StaleAfter: now.Add(time.Hour),
	}); err != nil {
		t.Fatal(err)
	}
	if err := store.UpsertSourceHealth(&state.SourceHealth{
		SourceName: "beads", Available: true, LastCheckAt: now,
	}); err != nil {
		t.Fatal(err)
	}
	score := 0.91
	stubRobotWork(t, func(ctx context.Context, _ *state.Store, cfg adapters.WorkCoordinationAdapterConfig, _ bool) (*adapters.WorkSection, error) {
		// Report a full verified queue only for the first project. Even a
		// well-formed ranking with a colliding bead ID cannot cross projects.
		identity, err := worksource.Capture(ctx, first)
		if err != nil {
			return nil, err
		}
		return &adapters.WorkSection{
			Available: true, Verification: &adapters.WorkVerification{Source: &identity},
			Ready:   []adapters.WorkItem{{ID: "ready"}},
			Blocked: []adapters.WorkItem{{ID: "shared", Score: &score, Unblocks: 4}},
		}, nil
	})
	inspect := func(project, id string) *InspectWorkOutput {
		t.Helper()
		out, err := GetInspectWork(InspectWorkOptions{ProjectDir: project, BeadID: id, Store: store})
		if err != nil {
			t.Fatal(err)
		}
		return out
	}
	a := inspect(first, "shared")
	if !a.Success || a.SchemaID != defaultRobotSchemaID("inspect-work") || a.Detail.Title != "First project" ||
		a.Detail.Queue != "blocked" || a.Detail.BlockedByCount != 2 || a.Detail.Priority != 1 || len(a.Detail.Labels) != 2 ||
		a.Detail.Score == nil || *a.Detail.Score != score || a.Detail.UnblocksCount != 4 || a.Detail.Assignee != "" {
		t.Fatalf("first project's blocked detail: %+v", a)
	}
	if diagnosticSectionByKind(a.Diagnostics, "work_state") == nil || diagnosticSectionByKind(a.Diagnostics, "source_health") == nil {
		t.Fatalf("missing drill-down diagnostics: %+v", a.Diagnostics)
	}
	b := inspect(second, "shared")
	if !b.Success || b.Detail.Title != "Second project" || b.Detail.Queue != "in_progress" || b.Detail.Assignee != "GreenLake" ||
		b.Detail.ClaimedAt == "" || b.Detail.Priority != 3 || b.Detail.Score != nil || b.Detail.UnblocksCount != 0 {
		t.Fatalf("second project's uncapped detail: %+v", b)
	}
	for _, tc := range []struct{ project, id, queue string }{
		{first, "ready", "ready"}, {first, "unqueued", "open"}, {second, "closed", "closed"},
	} {
		if out := inspect(tc.project, tc.id); !out.Success || out.Detail.Queue != tc.queue {
			t.Fatalf("queue for %s: %+v", tc.id, out)
		}
	}
	if out := inspect(second, "ready"); out.Success || out.ErrorCode != ErrCodeBeadNotFound {
		t.Fatalf("verified absence: %+v", out)
	}
	if out := inspect(missing, "shared"); out.Success || out.ErrorCode != ErrCodeStaleWorkCoordination {
		t.Fatalf("missing source returned a bead or claimed absence: %+v", out)
	}
}

func TestInspectCoordinationIncompleteInbox(t *testing.T) {
	t.Parallel()
	cfg := config.Default()
	cfg.Alerts.MailBacklogThreshold = 0
	disabled := adapters.MailBacklogThreshold(cfg)
	for _, tc := range []struct {
		name      string
		lower     bool
		threshold int
		status    string
		kind      string
	}{
		{"exact below", false, 6, "healthy", ""},
		{"lower bound below", true, 6, "warning", "mail_backlog_unverified"},
		{"lower bound at threshold", true, 5, "warning", "mail_backlog"},
		{"exact above", false, 4, "warning", "mail_backlog"},
		{"disabled", true, disabled, "healthy", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			now := time.Now()
			row := state.RuntimeCoordination{
				AgentName: "BlueLake", UnreadCount: 5, UnreadLowerBound: tc.lower,
				CollectedAt: now, StaleAfter: now.Add(time.Hour),
			}
			detail := inspectCoordinationDetailFromRuntime(&row, nil, nil, tc.threshold)
			if detail.Health.Status != tc.status || detail.Mail.UnreadLowerBound != tc.lower {
				t.Fatalf("health=%+v mail=%+v", detail.Health, detail.Mail)
			}
			if tc.kind == "" {
				if len(detail.Problems) != 0 {
					t.Fatalf("unexpected problems: %+v", detail.Problems)
				}
				return
			}
			if len(detail.Problems) != 1 || detail.Problems[0].Kind != tc.kind || detail.Problems[0].Summary != detail.Health.Reason {
				t.Fatalf("health=%+v problems=%+v", detail.Health, detail.Problems)
			}
		})
	}
}

func TestGetInspectCoordinationUsesProjectionStore(t *testing.T) {
	t.Parallel()
	tmpDir := t.TempDir()
	store := openFastRobotStateStore(t, filepath.Join(tmpDir, "state.db"))

	t.Cleanup(func() {
		_ = store.Close()
	})

	now := time.Now().UTC()
	staleAfter := now.Add(time.Hour)
	if err := store.UpsertRuntimeCoordination(&state.RuntimeCoordination{
		ProjectDir:                   tmpDir,
		AgentName:                    "BlueLake",
		SessionName:                  "alpha",
		Pane:                         "%1",
		UnreadCount:                  6,
		PendingAckCount:              2,
		UrgentCount:                  1,
		LastMessageSubject:           "Need ack",
		LastMessageSubjectDisclosure: `{"disclosure_state":"visible"}`,
		LastMessagePreview:           "Please ack the handoff",
		LastMessagePreviewDisclosure: `{"disclosure_state":"preview_only","preview":"Please ack the handoff"}`,
		CollectedAt:                  now,
		StaleAfter:                   staleAfter,
	}); err != nil {
		t.Fatalf("UpsertRuntimeCoordination: %v", err)
	}
	if err := store.UpsertSourceHealth(&state.SourceHealth{
		SourceName:  "mail",
		Available:   true,
		Healthy:     false,
		Reason:      "mail poll delayed",
		LastCheckAt: now,
	}); err != nil {
		t.Fatalf("UpsertSourceHealth(mail): %v", err)
	}
	if err := store.UpsertRuntimeHandoff(&state.RuntimeHandoff{
		SessionName:      "alpha",
		WorkingDir:       canonicalAttentionProject(tmpDir),
		Status:           "waiting",
		Blockers:         `["mail ack"]`,
		AgentMailThreads: `["br-123"]`,
		CollectedAt:      now,
		StaleAfter:       staleAfter,
	}); err != nil {
		t.Fatalf("UpsertRuntimeHandoff: %v", err)
	}
	if err := store.CreateIncident(&state.Incident{
		ID:           "inc-demo",
		Title:        "Coordination incident",
		Fingerprint:  "incident:fingerprint",
		Family:       "coordination",
		Category:     "reservation_conflict",
		Status:       state.IncidentStatusOpen,
		Severity:     state.SeverityError,
		SessionNames: `["alpha"]`,
		AgentIDs:     `["BlueLake"]`,
		StartedAt:    now,
		LastEventAt:  now,
	}); err != nil {
		t.Fatalf("CreateIncident: %v", err)
	}

	output, err := GetInspectCoordination(InspectCoordinationOptions{AgentName: "BlueLake", Store: store, ProjectDir: tmpDir})
	if err != nil {
		t.Fatalf("GetInspectCoordination: %v", err)
	}
	if !output.Success {
		t.Fatalf("GetInspectCoordination failed: %+v", output.RobotResponse)
	}
	if output.SchemaID != defaultRobotSchemaID("inspect-coordination") {
		t.Fatalf("SchemaID = %q, want %q", output.SchemaID, defaultRobotSchemaID("inspect-coordination"))
	}
	if output.Detail.Mail.Unread != 6 || output.Detail.Handoff == nil || len(output.Detail.RelatedIncidents) != 1 {
		t.Fatalf("Detail = %+v", output.Detail)
	}
	if diagnosticSectionByKind(output.Diagnostics, "coordination_problems") == nil {
		t.Fatalf("Diagnostics = %+v, want coordination_problems section", output.Diagnostics)
	}
}

func TestGetInspectQuotaUsesProjectionStore(t *testing.T) {
	t.Parallel()
	tmpDir := t.TempDir()
	store := openFastRobotStateStore(t, filepath.Join(tmpDir, "state.db"))

	t.Cleanup(func() {
		_ = store.Close()
	})

	now := time.Now().UTC()
	staleAfter := now.Add(time.Hour)
	if err := store.UpsertRuntimeQuota(&state.RuntimeQuota{
		Provider:      "anthropic",
		Account:       "default",
		UsedPct:       87,
		UsedPctKnown:  true,
		UsedPctSource: state.RuntimeQuotaUsedPctSourceTokens,
		IsActive:      true,
		Healthy:       true,
		CollectedAt:   now,
		StaleAfter:    staleAfter,
	}); err != nil {
		t.Fatalf("UpsertRuntimeQuota: %v", err)
	}
	if err := store.UpsertSourceHealth(&state.SourceHealth{
		SourceName:  "anthropic",
		Available:   true,
		Healthy:     true,
		LastCheckAt: now,
	}); err != nil {
		t.Fatalf("UpsertSourceHealth(anthropic): %v", err)
	}

	output, err := GetInspectQuota(InspectQuotaOptions{QuotaID: "anthropic/default", Store: store})
	if err != nil {
		t.Fatalf("GetInspectQuota: %v", err)
	}
	if !output.Success {
		t.Fatalf("GetInspectQuota failed: %+v", output.RobotResponse)
	}
	if output.SchemaID != defaultRobotSchemaID("inspect-quota") {
		t.Fatalf("SchemaID = %q, want %q", output.SchemaID, defaultRobotSchemaID("inspect-quota"))
	}
	if output.Detail.ID != "claude/default" || output.Detail.Provider != "claude" || output.Detail.Status != "warning" {
		t.Fatalf("Detail = %+v", output.Detail)
	}
	if diagnosticSectionByKind(output.Diagnostics, "quota_state") == nil {
		t.Fatalf("Diagnostics = %+v, want quota_state section", output.Diagnostics)
	}
}

func TestGetInspectQuotaAcceptsCanonicalProviderAlias(t *testing.T) {
	t.Parallel()
	tmpDir := t.TempDir()
	store := openFastRobotStateStore(t, filepath.Join(tmpDir, "state.db"))

	t.Cleanup(func() {
		_ = store.Close()
	})

	now := time.Now().UTC()
	if err := store.UpsertRuntimeQuota(&state.RuntimeQuota{
		Provider:      "anthropic",
		Account:       "default",
		UsedPct:       62,
		UsedPctKnown:  true,
		UsedPctSource: state.RuntimeQuotaUsedPctSourceProvider,
		IsActive:      true,
		Healthy:       true,
		CollectedAt:   now,
		StaleAfter:    now.Add(time.Hour),
	}); err != nil {
		t.Fatalf("UpsertRuntimeQuota: %v", err)
	}

	output, err := GetInspectQuota(InspectQuotaOptions{QuotaID: "claude/default", Store: store})
	if err != nil {
		t.Fatalf("GetInspectQuota: %v", err)
	}
	if !output.Success {
		t.Fatalf("GetInspectQuota failed: %+v", output.RobotResponse)
	}
	if output.Detail.Provider != "claude" || output.Detail.ID != "claude/default" || output.Detail.Account != "default" {
		t.Fatalf("Detail = %+v, want canonical claude/default quota", output.Detail)
	}
}

func TestGetInspectIncidentUsesStore(t *testing.T) {
	t.Parallel()
	tmpDir := t.TempDir()
	store := openFastRobotStateStore(t, filepath.Join(tmpDir, "state.db"))

	t.Cleanup(func() {
		_ = store.Close()
	})

	now := time.Now().UTC()
	cursor, err := store.AppendAttentionEvent(&state.StoredAttentionEvent{
		Ts:            now,
		SessionName:   "alpha",
		Category:      "incident",
		EventType:     "opened",
		Source:        "attention_feed",
		Actionability: state.ActionabilityActionRequired,
		Severity:      state.SeverityCritical,
		Summary:       "Repeated crash incident opened",
		DedupKey:      "incident:inc-demo",
	})
	if err != nil {
		t.Fatalf("AppendAttentionEvent: %v", err)
	}
	itemKey, err := store.ResolveAttentionItemKey(cursor)
	if err != nil {
		t.Fatalf("ResolveAttentionItemKey: %v", err)
	}
	snoozedUntil := now.Add(15 * time.Minute)
	if err := store.UpsertAttentionItemState(&state.AttentionItemState{
		ItemKey:              itemKey,
		DedupKey:             "incident:inc-demo",
		State:                state.AttentionStateSnoozed,
		SnoozedUntil:         &snoozedUntil,
		Pinned:               true,
		PinnedAt:             &now,
		PinnedBy:             "operator",
		HandledThroughCursor: cursor,
		CreatedAt:            now,
		UpdatedAt:            now,
	}); err != nil {
		t.Fatalf("UpsertAttentionItemState: %v", err)
	}
	if err := store.CreateIncident(&state.Incident{
		ID:               "inc-demo",
		Title:            "Repeated crash",
		Fingerprint:      "incident:fingerprint",
		Family:           "agent",
		Category:         "crash_loop",
		Status:           state.IncidentStatusInvestigating,
		Severity:         state.SeverityCritical,
		SessionNames:     `["alpha"]`,
		AgentIDs:         `["alpha:%1"]`,
		AlertCount:       3,
		EventCount:       5,
		FirstEventCursor: ptrInt64(cursor),
		LastEventCursor:  ptrInt64(cursor),
		StartedAt:        now.Add(-time.Hour),
		LastEventAt:      now,
		RootCause:        "quota exhaustion",
	}); err != nil {
		t.Fatalf("CreateIncident: %v", err)
	}

	output, err := GetInspectIncident(InspectIncidentOptions{IncidentID: "inc-demo", Store: store})
	if err != nil {
		t.Fatalf("GetInspectIncident: %v", err)
	}
	if !output.Success {
		t.Fatalf("GetInspectIncident failed: %+v", output.RobotResponse)
	}
	if output.SchemaID != defaultRobotSchemaID("inspect-incident") {
		t.Fatalf("SchemaID = %q, want %q", output.SchemaID, defaultRobotSchemaID("inspect-incident"))
	}
	if output.Detail.ID != "inc-demo" || output.Detail.Fingerprint != "incident:fingerprint" || output.Detail.Health.Status != "warning" {
		t.Fatalf("Detail = %+v", output.Detail)
	}
	if diagnosticSectionByKind(output.Diagnostics, "incident_evidence") == nil {
		t.Fatalf("Diagnostics = %+v, want incident_evidence section", output.Diagnostics)
	}
	attentionSection := diagnosticSectionByKind(output.Diagnostics, "attention_state")
	if attentionSection == nil || len(attentionSection.Entries) < 2 {
		t.Fatalf("Diagnostics = %+v, want attention_state section with cursor and state entries", output.Diagnostics)
	}
	wantHandledEvidence := fmt.Sprintf("handled_through_cursor=%d", cursor)
	foundHandled := false
	for _, entry := range attentionSection.Entries {
		for _, ev := range entry.Evidence {
			if ev == wantHandledEvidence {
				foundHandled = true
			}
		}
	}
	if !foundHandled {
		t.Fatalf("attention_state diagnostics %+v missing %q", attentionSection.Entries, wantHandledEvidence)
	}
}

// =============================================================================
// PrintReplay Tests
// =============================================================================

func TestPrintReplayMissingID(t *testing.T) {
	originalFormat := GetOutputFormat()
	SetOutputFormat(FormatTOON)
	t.Cleanup(func() { SetOutputFormat(originalFormat) })

	opts := ReplayOptions{
		Session:   "test-session",
		HistoryID: "",
	}

	output, err := captureStdout(t, func() error {
		return PrintReplay(opts)
	})
	var exitErr *ProcessExitError
	if !errors.As(err, &exitErr) || exitErr.ExitCode() != 1 || !exitErr.JSONWritten() {
		t.Fatalf("PrintReplay error = %T %v, want written exit-1 ProcessExitError", err, err)
	}

	var result ReplayOutput
	if err := json.Unmarshal([]byte(output), &result); err != nil {
		t.Fatalf("failed to parse output as JSON: %v", err)
	}
	if result.Success {
		t.Error("expected success=false when history ID is missing")
	}
	if result.ErrorCode != ErrCodeInvalidFlag {
		t.Errorf("expected error_code %s, got %s", ErrCodeInvalidFlag, result.ErrorCode)
	}
	if result.OutputFormat != string(FormatJSON) {
		t.Errorf("output_format = %q, want canonical failure format %q", result.OutputFormat, FormatJSON)
	}
}

func TestPrintReplayDryRun(t *testing.T) {
	opts := ReplayOptions{
		Session:   "test-session",
		HistoryID: "1234567890-abcd1234",
		DryRun:    true,
	}

	// Should not error even if session doesn't exist in dry-run mode
	err := PrintReplay(opts)
	if err != nil {
		// It's OK if it errors due to missing history
		t.Logf("PrintReplay dry-run returned: %v", err)
	}
}

func TestPrintReplayUsesRequestedSession(t *testing.T) {
	tmpDir := t.TempDir()
	oldDataHome := os.Getenv("XDG_DATA_HOME")
	if err := os.Setenv("XDG_DATA_HOME", tmpDir); err != nil {
		t.Fatalf("Setenv: %v", err)
	}
	t.Cleanup(func() {
		_ = os.Setenv("XDG_DATA_HOME", oldDataHome)
	})

	history.Clear()

	entry := history.NewEntry("origin-session", []string{"0"}, "echo hello", history.SourceCLI)
	entry.SetSuccess()
	if err := history.Append(entry); err != nil {
		t.Fatalf("Append: %v", err)
	}

	output, err := captureStdout(t, func() error {
		return PrintReplay(ReplayOptions{
			Session:   "target-session",
			HistoryID: entry.ID,
		})
	})
	var exitErr *ProcessExitError
	if !errors.As(err, &exitErr) || exitErr.ExitCode() != 1 || !exitErr.JSONWritten() {
		t.Fatalf("PrintReplay error = %T %v, want written exit-1 ProcessExitError", err, err)
	}

	var result ReplayOutput
	if err := json.Unmarshal([]byte(output), &result); err != nil {
		t.Fatalf("failed to parse replay output: %v", err)
	}
	if result.Session != "target-session" {
		t.Fatalf("Session = %q, want %q", result.Session, "target-session")
	}
	if result.Success {
		t.Fatal("Success = true, want false for missing requested session")
	}
	if result.ErrorCode != ErrCodeSessionNotFound {
		t.Fatalf("ErrorCode = %q, want %q", result.ErrorCode, ErrCodeSessionNotFound)
	}
	if !result.Replayed || result.SendResult == nil || result.SendResult.ErrorCode != ErrCodeSessionNotFound {
		t.Fatalf("executed replay did not preserve failed send result: %+v", result)
	}
}

func TestPrintReplayEmitsExecutedSendResultOnce(t *testing.T) {
	t.Setenv("XDG_DATA_HOME", t.TempDir())
	if err := history.Clear(); err != nil {
		t.Fatalf("Clear: %v", err)
	}

	entry := history.NewEntry("origin-session", []string{"%42"}, "echo once", history.SourceCLI)
	entry.SetSuccess()
	if err := history.Append(entry); err != nil {
		t.Fatalf("Append: %v", err)
	}

	originalSend := getReplaySend
	sendCalls := 0
	getReplaySend = func(opts SendOptions) (*SendOutput, error) {
		sendCalls++
		if opts.Session != "target-session" || opts.Message != entry.Prompt || len(opts.Panes) != 1 || opts.Panes[0] != "%42" {
			t.Fatalf("replay send options = %+v, want requested session and stored intent", opts)
		}
		return &SendOutput{
			RobotResponse: NewRobotResponse(true),
			Session:       opts.Session,
			SentAt:        time.Now().UTC(),
			Warnings:      []string{},
			Targets:       []string{"%42"},
			Successful:    []string{"%42"},
			Failed:        []SendError{},
		}, nil
	}
	t.Cleanup(func() { getReplaySend = originalSend })

	stdout, err := captureStdout(t, func() error {
		return PrintReplay(ReplayOptions{Session: "target-session", HistoryID: entry.ID})
	})
	if err != nil {
		t.Fatalf("PrintReplay: %v", err)
	}
	if sendCalls != 1 {
		t.Fatalf("replay send calls = %d, want exactly 1", sendCalls)
	}

	var result ReplayOutput
	if err := json.Unmarshal([]byte(stdout), &result); err != nil {
		t.Fatalf("decode replay output: %v\noutput=%s", err, stdout)
	}
	if !result.Success || !result.Replayed || result.Session != "target-session" ||
		len(result.TargetPanes) != 1 || result.TargetPanes[0] != "%42" ||
		result.SendResult == nil || len(result.SendResult.Successful) != 1 || result.SendResult.Successful[0] != "%42" {
		t.Fatalf("replay output = %+v, want the executed send result", result)
	}
}

func TestPrintReplayPreservesCanonicalTargetStrings(t *testing.T) {
	t.Setenv("XDG_DATA_HOME", t.TempDir())
	if err := history.Clear(); err != nil {
		t.Fatalf("Clear: %v", err)
	}

	entry := history.NewEntry("target-session", []string{"1.0", "%42"}, "echo targets", history.SourceCLI)
	entry.SetSuccess()
	if err := history.Append(entry); err != nil {
		t.Fatalf("Append: %v", err)
	}

	stdout, err := captureStdout(t, func() error {
		return PrintReplay(ReplayOptions{Session: "target-session", HistoryID: entry.ID, DryRun: true})
	})
	if err != nil {
		t.Fatalf("PrintReplay dry-run: %v", err)
	}
	var result ReplayOutput
	if err := json.Unmarshal([]byte(stdout), &result); err != nil {
		t.Fatalf("decode replay output: %v\noutput=%s", err, stdout)
	}
	if result.Replayed || result.SendResult != nil || !reflect.DeepEqual(result.TargetPanes, []string{"1.0", "%42"}) {
		t.Fatalf("canonical replay targets = %+v", result)
	}
}

func TestPrintReplayRealTmuxDeliversOnce(t *testing.T) {
	testutil.RequireTmuxThrottled(t)
	t.Setenv("XDG_DATA_HOME", t.TempDir())
	if err := history.Clear(); err != nil {
		t.Fatalf("Clear: %v", err)
	}

	sessionName := fmt.Sprintf("ntm_replay_once_%d", time.Now().UnixNano())
	projectDir := t.TempDir()
	paneID, err := tmux.DefaultClient.Run(
		"new-session", "-d", "-s", sessionName, "-c", projectDir,
		"-P", "-F", "#{pane_id}", "/bin/bash --noprofile --norc -i",
	)
	if err != nil {
		t.Fatalf("create replay session: %v", err)
	}
	paneID = strings.TrimSpace(paneID)
	if paneID == "" {
		t.Fatal("create replay session returned an empty pane ID")
	}
	t.Cleanup(func() { _ = tmux.DefaultClient.KillSession(sessionName) })

	shellDeadline := time.Now().Add(5 * time.Second)
	var shellOutput string
	for {
		shellOutput, err = tmux.CapturePaneOutput(paneID, 20)
		if err == nil && strings.TrimSpace(shellOutput) != "" {
			break
		}
		if time.Now().After(shellDeadline) {
			t.Fatalf("timed out waiting for replay pane shell: output=%q err=%v", shellOutput, err)
		}
		time.Sleep(25 * time.Millisecond)
	}

	readyPath := filepath.Join(t.TempDir(), "pane-ready")
	if err := tmux.PasteKeysWithDelay(
		paneID,
		fmt.Sprintf("printf ready > %q", readyPath),
		true,
		500*time.Millisecond,
	); err != nil {
		t.Fatalf("prepare replay pane: %v", err)
	}
	readyDeadline := time.Now().Add(5 * time.Second)
	for {
		data, readErr := os.ReadFile(readyPath)
		if readErr == nil && string(data) == "ready" {
			break
		}
		if readErr != nil && !os.IsNotExist(readErr) {
			t.Fatalf("read replay pane readiness marker: %v", readErr)
		}
		if time.Now().After(readyDeadline) {
			t.Fatalf("timed out waiting for replay pane readiness marker at %s", readyPath)
		}
		time.Sleep(25 * time.Millisecond)
	}

	marker := fmt.Sprintf("replay-once-%d", time.Now().UnixNano())
	markerPath := filepath.Join(t.TempDir(), "replay-markers.txt")
	prompt := fmt.Sprintf("printf '%%s\\n' %q >> %q", marker, markerPath)
	entry := history.NewEntry(sessionName, []string{paneID}, prompt, history.SourceCLI)
	entry.SetSuccess()
	if err := history.Append(entry); err != nil {
		t.Fatalf("Append: %v", err)
	}

	stdout, err := captureStdout(t, func() error {
		return PrintReplay(ReplayOptions{Session: sessionName, HistoryID: entry.ID})
	})
	if err != nil {
		t.Fatalf("PrintReplay: %v\noutput=%s", err, stdout)
	}
	var result ReplayOutput
	if err := json.Unmarshal([]byte(stdout), &result); err != nil {
		t.Fatalf("decode replay output: %v\noutput=%s", err, stdout)
	}
	if !result.Success || !result.Replayed || result.SendResult == nil || len(result.SendResult.Successful) != 1 {
		t.Fatalf("replay send output = %+v, want one successful target", result)
	}

	deadline := time.Now().Add(5 * time.Second)
	for {
		data, readErr := os.ReadFile(markerPath)
		if readErr == nil && strings.Contains(string(data), marker) {
			break
		}
		if readErr != nil && !os.IsNotExist(readErr) {
			t.Fatalf("read marker file: %v", readErr)
		}
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for replay marker at %s", markerPath)
		}
		time.Sleep(25 * time.Millisecond)
	}

	// Give a wrongly queued second shell command time to execute before the
	// final count. PrintReplay has already returned after submitting all sends.
	time.Sleep(250 * time.Millisecond)
	data, err := os.ReadFile(markerPath)
	if err != nil {
		t.Fatalf("read marker file: %v", err)
	}
	if count := strings.Count(string(data), marker); count != 1 {
		t.Fatalf("replay marker count = %d, want exactly 1; contents=%q", count, data)
	}
}

func TestReplayOutputStructure(t *testing.T) {
	t.Parallel()
	output := ReplayOutput{
		RobotResponse: NewRobotResponse(true),
		Session:       "test",
		HistoryID:     "1234567890-abcd",
		OriginalCmd:   "echo hello",
		TargetPanes:   []string{"0", "1.0"},
		Replayed:      true,
	}

	data, err := json.Marshal(output)
	if err != nil {
		t.Fatalf("failed to marshal ReplayOutput: %v", err)
	}

	var parsed map[string]interface{}
	if err := json.Unmarshal(data, &parsed); err != nil {
		t.Fatalf("failed to unmarshal: %v", err)
	}

	requiredFields := []string{"success", "timestamp", "session", "history_id"}
	for _, field := range requiredFields {
		if _, ok := parsed[field]; !ok {
			t.Errorf("missing required field: %s", field)
		}
	}
}

// =============================================================================
// PrintBeadsList Tests (require bd to be installed)
// =============================================================================

func TestPrintBeadsListDefaultOptions(t *testing.T) {
	if runIsolatedRobotTest(t) {
		return
	}
	opts := BeadsListOptions{}

	// This will fail if bd is not installed or .beads/ doesn't exist
	// but we're testing that the function handles options correctly
	err := PrintBeadsList(opts)
	if err != nil {
		t.Logf("PrintBeadsList returned error (expected if bd not available): %v", err)
	}
}

func TestPrintBeadsListWithFilters(t *testing.T) {
	if runIsolatedRobotTest(t) {
		return
	}
	opts := BeadsListOptions{
		Status:   "open",
		Priority: "P2",
		Type:     "task",
		Limit:    5,
	}

	err := PrintBeadsList(opts)
	if err != nil {
		t.Logf("PrintBeadsList with filters returned error: %v", err)
	}
}

func TestPrintBeadsListPriorityNormalization(t *testing.T) {
	if runIsolatedRobotTest(t) {
		return
	}
	// Test that P0-P4 gets normalized to 0-4
	opts := BeadsListOptions{
		Priority: "P1",
		Limit:    3,
	}

	err := PrintBeadsList(opts)
	if err != nil {
		t.Logf("PrintBeadsList with P1 priority returned error: %v", err)
	}

	// Test numeric priority
	opts.Priority = "2"
	err = PrintBeadsList(opts)
	if err != nil {
		t.Logf("PrintBeadsList with numeric priority returned error: %v", err)
	}
}

// =============================================================================
// Bead Management Function Tests
// =============================================================================

func TestPrintBeadClaimMissingID(t *testing.T) {
	opts := BeadClaimOptions{
		BeadID: "",
	}

	output, err := captureStdout(t, func() error {
		return PrintBeadClaim(opts)
	})
	var exitErr *ProcessExitError
	if !errors.As(err, &exitErr) || exitErr.ExitCode() != 1 || !exitErr.JSONWritten() {
		t.Fatalf("PrintBeadClaim error = %T %v, want written exit-1 ProcessExitError", err, err)
	}

	var result BeadClaimOutput
	if err := json.Unmarshal([]byte(output), &result); err != nil {
		t.Fatalf("failed to parse output as JSON: %v", err)
	}
	if result.Success {
		t.Error("expected success=false when bead ID is missing")
	}
	if result.ErrorCode != ErrCodeInvalidFlag {
		t.Errorf("expected error_code %s, got %s", ErrCodeInvalidFlag, result.ErrorCode)
	}
}

func TestPrintBeadClaimConflictReturnsTypedProcessFailure(t *testing.T) {
	stdout, err := captureStdout(t, func() error {
		return PrintBeadClaim(BeadClaimOptions{
			BeadID: "ntm-owned", Assignee: "RedStone",
			Deps: &BeadClaimDependencies{ClaimBead: func(context.Context, string, string, string) (bv.BeadClaimResult, error) {
				return bv.BeadClaimResult{}, bv.ErrBeadAlreadyClaimed
			}},
		})
	})
	var exitErr *ProcessExitError
	if !errors.As(err, &exitErr) || exitErr.ExitCode() != 1 || !exitErr.JSONWritten() {
		t.Fatalf("PrintBeadClaim error = %T %v, want written exit-1 ProcessExitError", err, err)
	}
	var output BeadClaimOutput
	if decodeErr := json.Unmarshal([]byte(stdout), &output); decodeErr != nil {
		t.Fatalf("decode conflict output: %v", decodeErr)
	}
	if output.Success || output.ErrorCode != ErrCodeResourceBusy || output.Actor != "RedStone" {
		t.Fatalf("conflict output = %+v", output)
	}
}

func TestBeadClaimOutputStructure(t *testing.T) {
	t.Parallel()
	output := BeadClaimOutput{
		RobotResponse: NewRobotResponse(true),
		BeadID:        "ntm-abc123",
		Title:         "Test bead",
		PrevStatus:    "open",
		NewStatus:     "in_progress",
		Claimed:       true,
	}

	data, err := json.Marshal(output)
	if err != nil {
		t.Fatalf("failed to marshal BeadClaimOutput: %v", err)
	}

	var parsed map[string]interface{}
	if err := json.Unmarshal(data, &parsed); err != nil {
		t.Fatalf("failed to unmarshal: %v", err)
	}

	requiredFields := []string{"success", "timestamp", "bead_id", "claimed"}
	for _, field := range requiredFields {
		if _, ok := parsed[field]; !ok {
			t.Errorf("missing required field: %s", field)
		}
	}
}

func TestGetBeadClaimUsesAtomicActorAndIsIdempotent(t *testing.T) {
	project := t.TempDir()
	if err := os.Mkdir(filepath.Join(project, ".beads"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Chdir(project)
	calls := 0
	deps := &BeadClaimDependencies{
		ClaimBead: func(_ context.Context, dir, beadID, actor string) (bv.BeadClaimResult, error) {
			calls++
			if dir != project || beadID != "ntm-atomic" || actor != "BlueLake" {
				t.Fatalf("claim args dir=%q bead=%q actor=%q", dir, beadID, actor)
			}
			return bv.BeadClaimResult{ID: beadID, Title: "Atomic claim", Actor: actor, Status: "in_progress"}, nil
		},
	}
	opts := BeadClaimOptions{BeadID: "ntm-atomic", Assignee: "BlueLake", Deps: deps}
	for i := 0; i < 2; i++ {
		output, err := GetBeadClaim(opts)
		if err != nil {
			t.Fatalf("GetBeadClaim: %v", err)
		}
		if !output.Success || !output.Claimed || output.Actor != "BlueLake" || output.NewStatus != "in_progress" {
			t.Fatalf("output=%+v", output)
		}
	}
	if calls != 2 {
		t.Fatalf("claim calls=%d, want 2 idempotent atomic attempts", calls)
	}
}

func TestGetBeadClaimBindsDiscoveredProjectBeforeAtomicCommand(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("requires POSIX shell fixture")
	}
	parent := t.TempDir()
	project := filepath.Join(parent, "selected")
	child := filepath.Join(project, "src", "nested")
	missingTracker := filepath.Join(parent, "selected-without-tracker")
	binDir := filepath.Join(parent, "bin")
	for _, dir := range []string{
		filepath.Join(parent, ".beads"),
		filepath.Join(project, ".beads"),
		filepath.Join(project, ".ntm"),
		child,
		filepath.Join(missingTracker, ".ntm"),
		binDir,
	} {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	for _, dir := range []string{project, missingTracker} {
		if err := os.WriteFile(filepath.Join(dir, ".ntm", "config.toml"), nil, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	canonicalProject, err := filepath.EvalSymlinks(project)
	if err != nil {
		t.Fatal(err)
	}
	logPath := filepath.Join(parent, "claims.log")
	script := `#!/bin/sh
printf '%s\n' "$*" >> "$NTM_TEST_BEAD_CLAIM_LOG"
if [ "$PWD" != "$NTM_TEST_BEAD_CLAIM_PROJECT" ]; then
  printf 'wrong project: %s\n' "$PWD" >&2
  exit 21
fi
if [ "$BEADS_DIR" != "$NTM_TEST_BEAD_CLAIM_PROJECT/.beads" ]; then
  printf 'wrong Beads directory: %s\n' "$BEADS_DIR" >&2
  exit 22
fi
if [ -n "${BEADS_DB+x}${BD_DB+x}${BD_DATABASE+x}${BEADS_JSONL+x}${BEADS_CACHE_DIR+x}" ]; then
  printf 'foreign tracker override inherited\n' >&2
  exit 23
fi
if [ "$*" != '--lock-timeout 5000 update ntm-atomic --claim --actor BlueLake --json' ]; then
  printf 'unexpected claim command: %s\n' "$*" >&2
  exit 24
fi
if [ "$NTM_TEST_BEAD_CLAIM_NO_DB" = 1 ]; then
  printf 'no beads database found; use '\''br --no-db'\''\n' >&2
  exit 1
fi
printf '%s\n' '[{"id":"ntm-atomic","title":"Atomic claim","status":"in_progress"}]'
`
	if err := os.WriteFile(filepath.Join(binDir, "br"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", binDir+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("NTM_TEST_BEAD_CLAIM_LOG", logPath)
	t.Setenv("NTM_TEST_BEAD_CLAIM_PROJECT", canonicalProject)
	for _, key := range []string{"BEADS_DIR", "BEADS_DB", "BD_DB", "BD_DATABASE", "BEADS_JSONL", "BEADS_CACHE_DIR"} {
		t.Setenv(key, filepath.Join(parent, "foreign", key))
	}

	for _, tc := range []struct {
		name        string
		cwd         string
		noDB        bool
		wantSuccess bool
		wantCalls   int
	}{
		{name: "project root", cwd: project, wantSuccess: true, wantCalls: 1},
		{name: "project child", cwd: child, wantSuccess: true, wantCalls: 2},
		{name: "selected project cannot use parent tracker", cwd: missingTracker, wantCalls: 2},
		{name: "missing database does not fall back to no-db", cwd: project, noDB: true, wantCalls: 3},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Chdir(tc.cwd)
			if tc.noDB {
				t.Setenv("NTM_TEST_BEAD_CLAIM_NO_DB", "1")
			} else {
				t.Setenv("NTM_TEST_BEAD_CLAIM_NO_DB", "0")
			}
			output, err := GetBeadClaim(BeadClaimOptions{BeadID: "ntm-atomic", Assignee: "BlueLake"})
			if err != nil {
				t.Fatalf("GetBeadClaim: %v", err)
			}
			if output.Success != tc.wantSuccess || output.Claimed != tc.wantSuccess || output.Actor != "BlueLake" {
				t.Fatalf("output=%+v, want success=%v", output, tc.wantSuccess)
			}
			if tc.wantSuccess && (output.Title != "Atomic claim" || output.NewStatus != "in_progress") {
				t.Fatalf("successful claim output=%+v", output)
			}
			if !tc.wantSuccess && output.ErrorCode != ErrCodeInternalError {
				t.Fatalf("failed claim output=%+v", output)
			}
			if tc.noDB && !strings.Contains(output.Error, "no beads database found") {
				t.Fatalf("missing-database error not preserved: %+v", output)
			}
			calls, err := os.ReadFile(logPath)
			if err != nil {
				t.Fatal(err)
			}
			if got := strings.Count(string(calls), "\n"); got != tc.wantCalls {
				t.Fatalf("claim calls=%d, want %d: %s", got, tc.wantCalls, calls)
			}
		})
	}
}

func TestGetBeadClaimClassifiesOtherActorConflict(t *testing.T) {
	output, err := GetBeadClaim(BeadClaimOptions{
		BeadID:   "ntm-owned",
		Assignee: "BlueLake",
		Deps: &BeadClaimDependencies{ClaimBead: func(context.Context, string, string, string) (bv.BeadClaimResult, error) {
			return bv.BeadClaimResult{}, bv.ErrBeadAlreadyClaimed
		}},
	})
	if err != nil {
		t.Fatalf("GetBeadClaim: %v", err)
	}
	if output.Success || output.Claimed || output.ErrorCode != ErrCodeResourceBusy || output.Actor != "BlueLake" {
		t.Fatalf("conflict output=%+v", output)
	}
}

func TestPrintBeadCreateMissingTitle(t *testing.T) {
	opts := BeadCreateOptions{
		Title: "",
		Type:  "task",
	}

	output, err := captureStdout(t, func() error {
		return PrintBeadCreate(opts)
	})
	var exitErr *ProcessExitError
	if !errors.As(err, &exitErr) || exitErr.ExitCode() != 1 || !exitErr.JSONWritten() {
		t.Fatalf("PrintBeadCreate error = %T %v, want written exit-1 ProcessExitError", err, err)
	}

	var result BeadCreateOutput
	if err := json.Unmarshal([]byte(output), &result); err != nil {
		t.Fatalf("failed to parse output as JSON: %v", err)
	}
	if result.Success {
		t.Error("expected success=false when title is missing")
	}
	if result.ErrorCode != ErrCodeInvalidFlag {
		t.Errorf("expected error_code %s, got %s", ErrCodeInvalidFlag, result.ErrorCode)
	}
}

func TestBeadCreateOutputStructure(t *testing.T) {
	t.Parallel()
	output := BeadCreateOutput{
		RobotResponse: NewRobotResponse(true),
		BeadID:        "ntm-xyz789",
		Title:         "New feature",
		Type:          "feature",
		Priority:      "P2",
		Created:       true,
	}

	data, err := json.Marshal(output)
	if err != nil {
		t.Fatalf("failed to marshal BeadCreateOutput: %v", err)
	}

	var parsed map[string]interface{}
	if err := json.Unmarshal(data, &parsed); err != nil {
		t.Fatalf("failed to unmarshal: %v", err)
	}

	requiredFields := []string{"success", "timestamp", "bead_id", "title", "created"}
	for _, field := range requiredFields {
		if _, ok := parsed[field]; !ok {
			t.Errorf("missing required field: %s", field)
		}
	}
}

func TestPrintBeadShowMissingID(t *testing.T) {
	opts := BeadShowOptions{
		BeadID: "",
	}

	output, err := captureStdout(t, func() error {
		return PrintBeadShow(opts)
	})
	var exitErr *ProcessExitError
	if !errors.As(err, &exitErr) || exitErr.ExitCode() != 1 || !exitErr.JSONWritten() {
		t.Fatalf("PrintBeadShow error = %T %v, want written exit-1 ProcessExitError", err, err)
	}

	var result BeadShowOutput
	if err := json.Unmarshal([]byte(output), &result); err != nil {
		t.Fatalf("failed to parse output as JSON: %v", err)
	}
	if result.Success {
		t.Error("expected success=false when bead ID is missing")
	}
	if result.ErrorCode != ErrCodeInvalidFlag {
		t.Errorf("expected error_code %s, got %s", ErrCodeInvalidFlag, result.ErrorCode)
	}
}

func TestBeadShowOutputStructure(t *testing.T) {
	t.Parallel()
	output := BeadShowOutput{
		RobotResponse: NewRobotResponse(true),
		BeadID:        "ntm-abc123",
		Title:         "Test bead",
		Status:        "open",
		Priority:      "P2",
		Type:          "task",
	}

	data, err := json.Marshal(output)
	if err != nil {
		t.Fatalf("failed to marshal BeadShowOutput: %v", err)
	}

	var parsed map[string]interface{}
	if err := json.Unmarshal(data, &parsed); err != nil {
		t.Fatalf("failed to unmarshal: %v", err)
	}

	requiredFields := []string{"success", "timestamp", "bead_id", "title", "status"}
	for _, field := range requiredFields {
		if _, ok := parsed[field]; !ok {
			t.Errorf("missing required field: %s", field)
		}
	}
}

func TestPrintBeadCloseMissingID(t *testing.T) {
	opts := BeadCloseOptions{
		BeadID: "",
	}

	output, err := captureStdout(t, func() error {
		return PrintBeadClose(opts)
	})
	var exitErr *ProcessExitError
	if !errors.As(err, &exitErr) || exitErr.ExitCode() != 1 || !exitErr.JSONWritten() {
		t.Fatalf("PrintBeadClose error = %T %v, want written exit-1 ProcessExitError", err, err)
	}

	var result BeadCloseOutput
	if err := json.Unmarshal([]byte(output), &result); err != nil {
		t.Fatalf("failed to parse output as JSON: %v", err)
	}
	if result.Success {
		t.Error("expected success=false when bead ID is missing")
	}
	if result.ErrorCode != ErrCodeInvalidFlag {
		t.Errorf("expected error_code %s, got %s", ErrCodeInvalidFlag, result.ErrorCode)
	}
}

func TestBeadCloseOutputStructure(t *testing.T) {
	t.Parallel()
	output := BeadCloseOutput{
		RobotResponse: NewRobotResponse(true),
		BeadID:        "ntm-abc123",
		Title:         "Completed task",
		PrevStatus:    "in_progress",
		NewStatus:     "closed",
		Closed:        true,
	}

	data, err := json.Marshal(output)
	if err != nil {
		t.Fatalf("failed to marshal BeadCloseOutput: %v", err)
	}

	var parsed map[string]interface{}
	if err := json.Unmarshal(data, &parsed); err != nil {
		t.Fatalf("failed to unmarshal: %v", err)
	}

	requiredFields := []string{"success", "timestamp", "bead_id", "closed"}
	for _, field := range requiredFields {
		if _, ok := parsed[field]; !ok {
			t.Errorf("missing required field: %s", field)
		}
	}
}

// =============================================================================
// Edge Cases and Error Handling Tests
// =============================================================================

func TestExtractFileReferencesEdgeCases(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name     string
		lines    []string
		minCount int
	}{
		{
			name:     "empty lines",
			lines:    []string{},
			minCount: 0,
		},
		{
			name:     "lines with only whitespace",
			lines:    []string{"   ", "\t\t", ""},
			minCount: 0,
		},
		{
			name:     "file path at end of line",
			lines:    []string{"editing file internal/robot/tui_parity.go"},
			minCount: 1,
		},
		{
			name:     "multiple paths on one line",
			lines:    []string{"modified main.go and config.yaml and util.go"},
			minCount: 3,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			result := extractFileReferences(tt.lines)
			if len(result) < tt.minCount {
				t.Errorf("expected at least %d file references, got %d: %v", tt.minCount, len(result), result)
			}
		})
	}
}

func TestDetectErrorsEdgeCases(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name      string
		lines     []string
		wantCount int
	}{
		{
			name:      "empty input",
			lines:     []string{},
			wantCount: 0,
		},
		{
			name:      "error in middle of word should not match",
			lines:     []string{"terror is not an error"},
			wantCount: 0,
		},
		{
			name:      "Error at start of line",
			lines:     []string{"Error: something bad"},
			wantCount: 1,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			result := detectErrors(tt.lines)
			if len(result) != tt.wantCount {
				t.Errorf("expected %d errors, got %d: %v", tt.wantCount, len(result), result)
			}
		})
	}
}

// TestGetPaletteXFEnabledKnob is the WS6 behavior proof for the KEPT
// integrations.xf.enabled knob (bd-ws6-config-truth-ienmd.2 escalated it from
// removal to keep): flipping the knob adds/removes the built-in xf-search
// palette entry.
func TestGetPaletteXFEnabledKnob(t *testing.T) {
	hasXFSearch := func(out *PaletteOutput) bool {
		for _, cmd := range out.Commands {
			if cmd.Key == "xf-search" {
				return true
			}
		}
		return false
	}

	cfg := config.Default()
	cfg.Integrations.XF.Enabled = true
	out, err := GetPalette(cfg, PaletteOptions{})
	if err != nil {
		t.Fatalf("GetPalette(xf enabled): %v", err)
	}
	if !hasXFSearch(out) {
		t.Fatal("xf.enabled=true must inject the xf-search palette entry")
	}

	cfg = config.Default()
	cfg.Integrations.XF.Enabled = false
	out, err = GetPalette(cfg, PaletteOptions{})
	if err != nil {
		t.Fatalf("GetPalette(xf disabled): %v", err)
	}
	if hasXFSearch(out) {
		t.Fatal("xf.enabled=false must not inject the xf-search palette entry")
	}
}

func TestGetBeadShow_IncludeComments(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("stub br uses POSIX sh")
	}
	binDir := t.TempDir()
	brScript := `#!/bin/sh
cat <<'JSON'
[
  {
    "id": "bd-test-1",
    "title": "Sample bead",
    "status": "open",
    "issue_type": "task",
    "priority": 1,
    "description": "Details",
    "comments": [
      {"author": "alice", "created_at": "2026-11-26T00:00:00Z", "text": "Primary text comment"},
      {"author": "bob", "created_at": "2026-11-26T00:01:00Z", "body": "Legacy body comment"}
    ]
  }
]
JSON
`
	if err := os.WriteFile(filepath.Join(binDir, "br"), []byte(brScript), 0o755); err != nil {
		t.Fatalf("write stub br: %v", err)
	}
	t.Setenv("PATH", binDir+string(os.PathListSeparator)+os.Getenv("PATH"))

	withComments, err := GetBeadShow(BeadShowOptions{BeadID: "bd-test-1", IncludeComments: true})
	if err != nil {
		t.Fatalf("GetBeadShow(IncludeComments=true): %v", err)
	}
	if !withComments.Success || len(withComments.Comments) != 2 {
		t.Fatalf("expected 2 comments, got success=%v comments=%+v", withComments.Success, withComments.Comments)
	}
	if withComments.Comments[0].Author != "alice" || withComments.Comments[0].Body != "Primary text comment" {
		t.Fatalf("comment[0] = %+v, want alice/Primary text comment", withComments.Comments[0])
	}
	if withComments.Comments[1].Author != "bob" || withComments.Comments[1].Body != "Legacy body comment" {
		t.Fatalf("comment[1] = %+v, want bob/Legacy body comment", withComments.Comments[1])
	}

	withoutComments, err := GetBeadShow(BeadShowOptions{BeadID: "bd-test-1", IncludeComments: false})
	if err != nil {
		t.Fatalf("GetBeadShow(IncludeComments=false): %v", err)
	}
	if !withoutComments.Success || len(withoutComments.Comments) != 0 {
		t.Fatalf("expected comments omitted when IncludeComments=false, got %+v", withoutComments.Comments)
	}
}
