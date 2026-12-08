package scanner

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestParseCreatedBeadID(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name    string
		input   string
		want    string
		wantErr bool
	}{
		{
			name:  "single object",
			input: `{"id":"bd-123"}`,
			want:  "bd-123",
		},
		{
			name:  "array fallback",
			input: `[{"id":"bd-456"}]`,
			want:  "bd-456",
		},
		{
			name:    "empty id",
			input:   `{"id":""}`,
			wantErr: true,
		},
		{
			name:    "invalid json",
			input:   `not-json`,
			wantErr: true,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			got, err := parseCreatedBeadID(tc.input)
			if tc.wantErr {
				if err == nil {
					t.Fatalf("parseCreatedBeadID(%q) error = nil, want error", tc.input)
				}
				return
			}
			if err != nil {
				t.Fatalf("parseCreatedBeadID(%q) error = %v", tc.input, err)
			}
			if got != tc.want {
				t.Fatalf("parseCreatedBeadID(%q) = %q, want %q", tc.input, got, tc.want)
			}
		})
	}
}

func TestSeverityToPriorityBridge(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name     string
		severity Severity
		want     BeadPriority
	}{
		{"critical maps to P0", SeverityCritical, BeadPriorityP0},
		{"warning maps to P1", SeverityWarning, BeadPriorityP1},
		{"info maps to P3", SeverityInfo, BeadPriorityP3},
		{"unknown maps to P2", Severity("unknown"), BeadPriorityP2},
		{"empty maps to P2", Severity(""), BeadPriorityP2},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			got := SeverityToPriority(tc.severity)
			if got != tc.want {
				t.Errorf("SeverityToPriority(%q) = %d, want %d", tc.severity, got, tc.want)
			}
		})
	}
}

// Note: TestSeverityMeetsThreshold exists in scanner_test.go

func TestFindingSignature(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name    string
		finding Finding
		want    string // partial match expected
	}{
		{
			name: "with rule ID",
			finding: Finding{
				File:   "src/main.go",
				Line:   42,
				RuleID: "G101",
			},
			want: "src/main.go:42:G101",
		},
		{
			name: "without rule ID uses message hash",
			finding: Finding{
				File:     "test.py",
				Line:     10,
				Category: "security",
				Message:  "hardcoded secret",
			},
			want: "test.py:10:security:", // starts with this, followed by hash
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			got := FindingSignature(tc.finding)
			if !strings.HasPrefix(got, tc.want) {
				t.Errorf("FindingSignature() = %q, want prefix %q", got, tc.want)
			}
		})
	}
}

func TestFindingSignatureConsistency(t *testing.T) {
	t.Parallel()

	// Same finding should produce same signature
	f1 := Finding{File: "a.go", Line: 1, RuleID: "R1"}
	f2 := Finding{File: "a.go", Line: 1, RuleID: "R1"}

	sig1 := FindingSignature(f1)
	sig2 := FindingSignature(f2)

	if sig1 != sig2 {
		t.Errorf("Same findings should produce same signature: %q != %q", sig1, sig2)
	}

	// Different findings should produce different signatures
	f3 := Finding{File: "a.go", Line: 2, RuleID: "R1"}
	sig3 := FindingSignature(f3)

	if sig1 == sig3 {
		t.Errorf("Different findings should produce different signatures: both = %q", sig1)
	}
}

func TestBeadFromFinding(t *testing.T) {
	t.Parallel()

	finding := Finding{
		File:       "internal/auth/login.go",
		Line:       42,
		Column:     15,
		Severity:   SeverityCritical,
		Category:   "security",
		RuleID:     "G401",
		Message:    "Use of weak cryptographic primitive",
		Suggestion: "Use crypto/rand instead",
	}

	spec := BeadFromFinding(finding, "myproject")

	// Check title format
	if !strings.HasPrefix(spec.Title, "[CRITICAL]") {
		t.Errorf("Title should start with [CRITICAL], got: %s", spec.Title)
	}
	if !strings.Contains(spec.Title, "G401") {
		t.Errorf("Title should contain rule ID G401, got: %s", spec.Title)
	}

	// Check type
	if spec.Type != "bug" {
		t.Errorf("Type = %q, want %q", spec.Type, "bug")
	}

	// Check priority maps correctly
	if spec.Priority != int(BeadPriorityP0) {
		t.Errorf("Priority = %d, want %d (P0 for critical)", spec.Priority, BeadPriorityP0)
	}

	// Check description contains file location
	if !strings.Contains(spec.Description, "internal/auth/login.go:42:15") {
		t.Errorf("Description should contain file:line:col, got: %s", spec.Description)
	}

	// Check description contains rule
	if !strings.Contains(spec.Description, "G401") {
		t.Errorf("Description should contain rule ID, got: %s", spec.Description)
	}

	// Check description contains suggestion
	if !strings.Contains(spec.Description, "crypto/rand") {
		t.Errorf("Description should contain suggestion, got: %s", spec.Description)
	}

	// Check signature is present
	if spec.Signature == "" {
		t.Error("Signature should not be empty")
	}

	// Check labels
	hasUBSLabel := false
	hasSeverityLabel := false
	for _, label := range spec.Labels {
		if label == "ubs-scan" {
			hasUBSLabel = true
		}
		if label == string(SeverityCritical) {
			hasSeverityLabel = true
		}
	}
	if !hasUBSLabel {
		t.Error("Labels should contain 'ubs-scan'")
	}
	if !hasSeverityLabel {
		t.Error("Labels should contain severity")
	}
}

func TestBeadFromFindingMinimal(t *testing.T) {
	t.Parallel()

	// Minimal finding without optional fields
	finding := Finding{
		File:     "test.go",
		Line:     1,
		Severity: SeverityInfo,
		Message:  "Test message",
	}

	spec := BeadFromFinding(finding, "")

	if spec.Title == "" {
		t.Error("Title should not be empty")
	}
	if spec.Type != "bug" {
		t.Errorf("Type = %q, want %q", spec.Type, "bug")
	}
	if spec.Priority != int(BeadPriorityP3) {
		t.Errorf("Priority = %d, want %d (P3 for info)", spec.Priority, BeadPriorityP3)
	}
}

func TestExtractSignatureFromDesc(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name string
		desc string
		want string
	}{
		{
			name: "explicit signature line",
			desc: "**File:** `test.go:42`\n\n**Signature:** src/main.go:10:G101\n\n---",
			want: "src/main.go:10:G101",
		},
		{
			name: "explicit signature with surrounding whitespace",
			desc: "Some text\n**Signature:**   spaced/sig:1:R1  \nMore text",
			want: "spaced/sig:1:R1",
		},
		{
			name: "legacy format fallback",
			desc: "**File:** `old/path.go:99`\n\nOther content",
			want: "old/path.go:99:ubs-legacy",
		},
		{
			name: "legacy format with column",
			desc: "**File:** `old/path.go:99:5`\n\nOther content",
			want: "old/path.go:99:5:ubs-legacy",
		},
		{
			name: "no signature detectable",
			desc: "Just some random text without any markers",
			want: "",
		},
		{
			name: "empty description",
			desc: "",
			want: "",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			got := extractSignatureFromDesc(tc.desc)
			if got != tc.want {
				t.Errorf("extractSignatureFromDesc() = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestBeadPriorityConstants(t *testing.T) {
	t.Parallel()

	// Verify priority values are correctly ordered
	if BeadPriorityP0 >= BeadPriorityP1 {
		t.Error("P0 should be less than P1")
	}
	if BeadPriorityP1 >= BeadPriorityP2 {
		t.Error("P1 should be less than P2")
	}
	if BeadPriorityP2 >= BeadPriorityP3 {
		t.Error("P2 should be less than P3")
	}
}

// fakeBr puts a stand-in br first on PATH that logs every call and answers
// list the way br does: it rejects --labels (exit 2) and otherwise returns one
// open ubs-scan bead in br's {"issues":[...]} envelope.
func fakeBr(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	calls := filepath.Join(dir, "calls")
	script := `#!/bin/sh
echo "$*" >> "` + calls + `"
for a in "$@"; do
  case "$a" in --labels*) echo "error: unexpected argument '--labels' found" >&2; exit 2 ;; esac
done
case " $* " in
  *" list "*) echo '{"issues":[{"id":"bd-gone","description":"**Signature:** /p/gone.go:3:go.x"}],"total":1}' ;;
esac
exit 0
`
	if err := os.WriteFile(filepath.Join(dir, "br"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	return calls
}

// --update-beads used br list flags br rejects, so no fixed finding was ever
// closed; and a scan that checked nothing must not close any.
func TestUpdateBeadsFromFindingsClosesFixedFindingsOnlyAfterAScan(t *testing.T) {
	calls := fakeBr(t)

	result, err := UpdateBeadsFromFindings(&ScanResult{NothingScanned: true}, BridgeConfig{})
	if err != nil || result.Created != 0 {
		t.Fatalf("nothing scanned: closed %+v, %v; want nothing closed", result, err)
	}
	if _, err := os.Stat(calls); !os.IsNotExist(err) {
		t.Fatalf("nothing scanned still ran br: %v", err)
	}

	result, err = UpdateBeadsFromFindings(&ScanResult{}, BridgeConfig{})
	if err != nil || result.Created != 1 {
		t.Fatalf("clean scan: %+v, %v; want the fixed finding's bead closed", result, err)
	}
	logged, err := os.ReadFile(calls)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(logged), "list --json --label ubs-scan --status open --status in_progress") ||
		!strings.Contains(string(logged), "close bd-gone") {
		t.Fatalf("br calls = %q, want the open ubs-scan list then close bd-gone", logged)
	}
}

func TestUpdateBeadsClosesOnlyScannedProjectsFindings(t *testing.T) {
	project := t.TempDir()
	local := filepath.Join(project, ".beads")
	other := t.TempDir()
	foreign := filepath.Join(other, ".beads")
	for _, tracker := range []string{local, foreign} {
		if err := os.Mkdir(tracker, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	bin := t.TempDir()
	script := `#!/bin/sh
set -eu
case " $* " in
  *" list "*) printf '[{"id":"bd-gone","description":"**Signature:** gone.go:3:old"}]\n' ;;
  *" close bd-gone "*) echo bd-gone > "$BEADS_DIR/closed" ;;
  *) exit 1 ;;
esac
`
	if err := os.WriteFile(filepath.Join(bin, "br"), []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("BEADS_DIR", foreign)
	out, err := UpdateBeadsFromFindings(&ScanResult{Project: other}, BridgeConfig{ScanTarget: project})
	if err != nil || out.Created != 1 || out.Errors != 0 {
		t.Fatalf("update scanned project: %+v, %v", out, err)
	}
	if data, err := os.ReadFile(filepath.Join(local, "closed")); err != nil || string(data) != "bd-gone\n" {
		t.Fatalf("selected tracker close = %q, %v", data, err)
	}
	if _, err := os.Stat(filepath.Join(foreign, "closed")); !os.IsNotExist(err) {
		t.Fatalf("unexpected foreign tracker write: %v", err)
	}

	// A single-file scan uses its enclosing tracker, stopping at a nested
	// repository even if that repository has no tracker yet.
	child := filepath.Join(project, "nested")
	if err := os.Mkdir(child, 0o700); err != nil {
		t.Fatal(err)
	}
	file := filepath.Join(child, "source.go")
	if err := os.WriteFile(file, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	cfg := BridgeConfig{ScanTarget: file}
	if got := cfg.trackerProject(other); got != project {
		t.Fatalf("file scan selected %q, want %q", got, project)
	}
	if err := os.WriteFile(filepath.Join(child, ".git"), []byte("gitdir: elsewhere"), 0o600); err != nil {
		t.Fatal(err)
	}
	if got := cfg.trackerProject(other); got != child {
		t.Fatalf("file scan crossed nested repository into %q", got)
	}
}
