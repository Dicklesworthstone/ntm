// Package scanner provides UBS integration including the beads bridge
// for automatic issue creation from scan findings.
package scanner

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/Dicklesworthstone/ntm/internal/bv"
)

// BeadPriority represents the priority level for beads issues.
type BeadPriority int

const (
	BeadPriorityP0 BeadPriority = 0 // Critical
	BeadPriorityP1 BeadPriority = 1 // Error/High
	BeadPriorityP2 BeadPriority = 2 // Warning/Medium
	BeadPriorityP3 BeadPriority = 3 // Info/Low
)

// BridgeConfig configures the UBS→Beads bridge.
type BridgeConfig struct {
	ScanTarget string // Path passed to UBS by the caller.
	// MinSeverity is the minimum severity threshold for auto-creating beads.
	// Findings below this severity are ignored.
	MinSeverity Severity
	// Labels are additional labels attached to created beads (always retaining
	// "ubs-scan" and the finding severity for deduplication/auto-close lookup).
	Labels []string
	// DryRun if true, prints what would be created without actually creating.
	DryRun bool
	// Verbose enables detailed output.
	Verbose bool
}

// BridgeResult contains the results of a bridge operation.
type BridgeResult struct {
	Created    int      `json:"created"`
	Skipped    int      `json:"skipped"`    // Below severity threshold
	Duplicates int      `json:"duplicates"` // Already exists
	Errors     int      `json:"errors"`
	BeadIDs    []string `json:"bead_ids,omitempty"`
	Messages   []string `json:"messages,omitempty"`
}

// SeverityToPriority maps UBS severity levels to beads priority.
func SeverityToPriority(sev Severity) BeadPriority {
	switch sev {
	case SeverityCritical:
		return BeadPriorityP0
	case SeverityWarning:
		return BeadPriorityP1 // Map warning to P1 (higher than P2)
	case SeverityInfo:
		return BeadPriorityP3
	default:
		return BeadPriorityP2
	}
}

// SeverityMeetsTreshold returns true if sev meets or exceeds the threshold.
// Unknown severities are treated as Info (lowest priority) to avoid false positives.
func SeverityMeetsThreshold(sev, threshold Severity) bool {
	severityOrder := map[Severity]int{
		SeverityCritical: 0,
		SeverityWarning:  1,
		SeverityInfo:     2,
	}
	sevVal, ok := severityOrder[sev]
	if !ok {
		sevVal = 2 // unknown → Info (least severe)
	}
	threshVal, ok := severityOrder[threshold]
	if !ok {
		threshVal = 2
	}
	return sevVal <= threshVal
}

// LegacyRuleID is used as the rule-ID component in finding signatures when
// the original rule ID is unknown.  Legacy bead descriptions created before
// explicit **Signature:** lines were added store only file:line in the
// **File:** markdown field.  When we reconstruct a dedup signature from that
// legacy format we append this constant so the signature has a consistent
// three-part structure (file:line:rule).
const LegacyRuleID = "ubs-legacy"

// FindingSignature generates a unique signature for a finding.
// Used for deduplication against existing beads.
func FindingSignature(f Finding) string {
	// Signature: file:line:rule_id OR file:line:category:message_hash
	key := fmt.Sprintf("%s:%d:%s", f.File, f.Line, f.RuleID)
	if f.RuleID == "" {
		// Fall back to message hash if no rule ID
		msgHash := sha256.Sum256([]byte(f.Message))
		key = fmt.Sprintf("%s:%d:%s:%s", f.File, f.Line, f.Category, hex.EncodeToString(msgHash[:8]))
	}
	return key
}

// BeadFromFinding creates a bead create command args from a Finding.
func BeadFromFinding(f Finding, project string) BeadSpec {
	priority := SeverityToPriority(f.Severity)
	signature := FindingSignature(f)

	// Build title: [{severity}] {rule_id}: {message} in {file}
	title := fmt.Sprintf("[%s] ", strings.ToUpper(string(f.Severity)))
	if f.RuleID != "" {
		title += f.RuleID + ": "
	}
	title += truncateMessage(f.Message, 60)
	title += fmt.Sprintf(" in %s", shortenPath(f.File))

	// Build description with full context
	var desc strings.Builder
	desc.WriteString(fmt.Sprintf("**File:** `%s:%d", f.File, f.Line))
	if f.Column > 0 {
		desc.WriteString(fmt.Sprintf(":%d", f.Column))
	}
	desc.WriteString("`\n\n")

	if f.RuleID != "" {
		desc.WriteString(fmt.Sprintf("**Rule:** `%s`", f.RuleID))
		if f.Category != "" {
			desc.WriteString(fmt.Sprintf(" (%s)", f.Category))
		}
		desc.WriteString("\n\n")
	} else if f.Category != "" {
		desc.WriteString(fmt.Sprintf("**Category:** %s\n\n", f.Category))
	}

	desc.WriteString(fmt.Sprintf("**Message:** %s\n\n", f.Message))

	if f.Suggestion != "" {
		desc.WriteString(fmt.Sprintf("**Suggested Fix:** %s\n\n", f.Suggestion))
	}

	// Embed a stable signature so future runs can deduplicate/close correctly.
	desc.WriteString(fmt.Sprintf("**Signature:** %s\n\n", signature))
	desc.WriteString(fmt.Sprintf("---\n*Auto-created by UBS scan at %s*", time.Now().Format(time.RFC3339)))

	return BeadSpec{
		Title:       title,
		Type:        "bug",
		Priority:    int(priority),
		Description: desc.String(),
		Labels:      []string{"ubs-scan", string(f.Severity)},
		Signature:   signature,
	}
}

// BeadSpec represents the specification for creating a bead.
type BeadSpec struct {
	Title       string
	Type        string
	Priority    int
	Description string
	Labels      []string
	Signature   string // For deduplication
}

// trackerProject uses the requested scan path for mutations. Only callers
// importing a standalone report rely on its declared project. For a single
// file, search its containing directories up to the nearest Git boundary.
func (cfg BridgeConfig) trackerProject(reported string) string {
	if cfg.ScanTarget == "" {
		return reported
	}
	info, err := os.Stat(cfg.ScanTarget)
	if err != nil || info.IsDir() {
		return cfg.ScanTarget
	}
	start := filepath.Dir(cfg.ScanTarget)
	for dir := start; ; dir = filepath.Dir(dir) {
		if _, err := os.Lstat(filepath.Join(dir, ".beads")); !os.IsNotExist(err) {
			return dir
		}
		if _, err := os.Lstat(filepath.Join(dir, ".git")); !os.IsNotExist(err) {
			return dir
		}
		if dir == filepath.Dir(dir) {
			return start
		}
	}
}

// CreateBeadsFromFindings creates beads from scan findings.
func CreateBeadsFromFindings(result *ScanResult, cfg BridgeConfig) (*BridgeResult, error) {
	if result == nil {
		return nil, fmt.Errorf("scan result is nil")
	}
	br := &BridgeResult{
		BeadIDs:  make([]string, 0),
		Messages: make([]string, 0),
	}

	// Load existing beads for deduplication
	projectDir := cfg.trackerProject(result.Project)
	existing, err := loadExistingSignatures(projectDir)
	if err != nil {
		br.Messages = append(br.Messages, fmt.Sprintf("Warning: could not load existing beads for dedup: %v", err))
		existing = make(map[string]bool)
	}

	for _, f := range result.Findings {
		// Check severity threshold
		if !SeverityMeetsThreshold(f.Severity, cfg.MinSeverity) {
			br.Skipped++
			continue
		}

		spec := BeadFromFinding(f, projectDir)
		if len(cfg.Labels) > 0 {
			seenLabels := make(map[string]struct{}, len(spec.Labels)+len(cfg.Labels))
			for _, lbl := range spec.Labels {
				seenLabels[lbl] = struct{}{}
			}
			for _, raw := range cfg.Labels {
				lbl := strings.TrimSpace(raw)
				if lbl == "" {
					continue
				}
				if _, exists := seenLabels[lbl]; !exists {
					seenLabels[lbl] = struct{}{}
					spec.Labels = append(spec.Labels, lbl)
				}
			}
		}

		// Check for duplicates
		if existing[spec.Signature] {
			br.Duplicates++
			if cfg.Verbose {
				br.Messages = append(br.Messages, fmt.Sprintf("Skipped duplicate: %s", spec.Title))
			}
			continue
		}

		// Create the bead
		if cfg.DryRun {
			br.Messages = append(br.Messages, fmt.Sprintf("Would create: %s", spec.Title))
			br.Created++
			continue
		}

		beadID, err := createBead(projectDir, spec)
		if err != nil {
			br.Errors++
			br.Messages = append(br.Messages, fmt.Sprintf("Error creating bead: %v", err))
			continue
		}

		br.Created++
		br.BeadIDs = append(br.BeadIDs, beadID)
		existing[spec.Signature] = true // Mark as existing for this run

		if cfg.Verbose {
			br.Messages = append(br.Messages, fmt.Sprintf("Created %s: %s", beadID, spec.Title))
		}
	}

	return br, nil
}

// createBead calls br create with the given spec in projectDir (process CWD when empty).
func createBead(projectDir string, spec BeadSpec) (string, error) {
	args := []string{
		"create",
		"--json",
		"--type", spec.Type,
		"--priority", fmt.Sprintf("%d", spec.Priority),
		"--description", spec.Description,
		"--title", spec.Title,
	}

	if len(spec.Labels) > 0 {
		args = append(args, "--labels", strings.Join(spec.Labels, ","))
	}

	output, err := bv.RunProjectBdContext(context.Background(), projectDir, args...)
	if err != nil {
		return "", fmt.Errorf("br create failed: %w", err)
	}

	id, err := parseCreatedBeadID(output)
	if err != nil {
		return "", err
	}
	return id, nil
}

func parseCreatedBeadID(output string) (string, error) {
	// br create returns a single object, but tolerate array output as a fallback.
	var singleResult struct {
		ID string `json:"id"`
	}
	if err := json.Unmarshal([]byte(output), &singleResult); err == nil {
		if singleResult.ID == "" {
			return "", fmt.Errorf("no bead ID returned")
		}
		return singleResult.ID, nil
	}

	var arrayResult []struct {
		ID string `json:"id"`
	}
	if err := json.Unmarshal([]byte(output), &arrayResult); err != nil {
		return "", fmt.Errorf("parsing br output: %w", err)
	}
	if len(arrayResult) == 0 || arrayResult[0].ID == "" {
		return "", fmt.Errorf("no bead ID returned")
	}
	return arrayResult[0].ID, nil
}

// ubsScanBeadListArgs lists open ubs-scan beads. br's list takes --label and
// one --status per value; the --labels / comma-joined form it rejects (exit 2)
// made --create-beads duplicate findings and --update-beads close none.
func ubsScanBeadListArgs() []string {
	return []string{"list", "--json", "--label", "ubs-scan", "--status", "open", "--status", "in_progress"}
}

// loadExistingSignatures loads signatures of existing UBS-created beads.
func loadExistingSignatures(projectDir string) (map[string]bool, error) {
	// Query beads with ubs-scan label that are open
	output, err := bv.RunProjectBdContext(context.Background(), projectDir, ubsScanBeadListArgs()...)
	if err != nil {
		return nil, fmt.Errorf("listing beads: %w", err)
	}

	var beads []struct {
		Description string `json:"description"`
	}
	if output == "" {
		return make(map[string]bool), nil
	}
	if beads, err = bv.UnmarshalBdList[struct {
		Description string `json:"description"`
	}](output); err != nil {
		// Empty list is fine
		return nil, fmt.Errorf("parsing beads: %w", err)
	}

	// Extract signatures from descriptions
	// We store signature as part of description: "---\n*Signature: ...*"
	// For simplicity, we'll use the title+file combo as a rough dedup key
	// More sophisticated: parse the File: line from description
	signatures := make(map[string]bool)
	for _, b := range beads {
		// Extract file:line from description if present
		sig := extractSignatureFromDesc(b.Description)
		if sig != "" {
			signatures[sig] = true
		}
	}

	return signatures, nil
}

// extractSignatureFromDesc extracts the file:line signature from a bead description.
func extractSignatureFromDesc(desc string) string {
	// Prefer explicit signature line
	for _, line := range strings.Split(desc, "\n") {
		line = strings.TrimSpace(line)
		if strings.HasPrefix(line, "**Signature:**") {
			return strings.TrimSpace(strings.TrimPrefix(line, "**Signature:**"))
		}
	}

	// Fallback: look for "**File:** `path:line" pattern (legacy format).
	// These descriptions predate the explicit **Signature:** line, so we
	// reconstruct a three-part signature using LegacyRuleID as the rule
	// component to keep the format consistent (file:line:rule).
	lines := strings.Split(desc, "\n")
	for _, line := range lines {
		if strings.HasPrefix(line, "**File:**") {
			// Extract the path:line part
			start := strings.Index(line, "`")
			end := strings.LastIndex(line, "`")
			if start != -1 && end > start {
				fileLine := line[start+1 : end]
				return fileLine + ":" + LegacyRuleID
			}
		}
	}
	return ""
}

// truncateMessage truncates a message to maxLen, adding ellipsis if needed.
// Respects UTF-8 rune boundaries.
func truncateMessage(msg string, maxLen int) string {
	if maxLen <= 0 {
		return ""
	}
	if len(msg) <= maxLen {
		return msg
	}
	if maxLen <= 3 {
		return "..."[:maxLen]
	}
	// Find last rune boundary at or before maxLen-3 bytes
	targetLen := maxLen - 3
	prevI := 0
	for i := range msg {
		if i > targetLen {
			return msg[:prevI] + "..."
		}
		prevI = i
	}
	return msg[:prevI] + "..."
}

// shortenPath returns the last N path components for readability.
func shortenPath(path string) string {
	parts := strings.Split(path, "/")
	if len(parts) <= 2 {
		return path
	}
	return strings.Join(parts[len(parts)-2:], "/")
}

// UpdateBeadsFromFindings closes beads for findings that no longer appear.
func UpdateBeadsFromFindings(result *ScanResult, cfg BridgeConfig) (*BridgeResult, error) {
	if result == nil {
		return nil, fmt.Errorf("scan result is nil")
	}
	br := &BridgeResult{
		Messages: make([]string, 0),
	}

	// With nothing scanned there are no findings to compare: closing beads
	// for "absent" findings would mark every open one fixed.
	if result.NothingScanned {
		br.Messages = append(br.Messages, "ubs scanned no supported files; open findings left unchanged")
		return br, nil
	}

	// Get current findings signatures
	currentSigs := make(map[string]bool)
	for _, f := range result.Findings {
		currentSigs[FindingSignature(f)] = true
	}

	// Get existing UBS beads
	projectDir := cfg.trackerProject(result.Project)
	output, err := bv.RunProjectBdContext(context.Background(), projectDir, ubsScanBeadListArgs()...)
	if err != nil {
		return nil, fmt.Errorf("listing beads: %w", err)
	}

	var beads []struct {
		ID          string `json:"id"`
		Description string `json:"description"`
	}
	if output == "" {
		return br, nil // No beads to update
	}
	if beads, err = bv.UnmarshalBdList[struct {
		ID          string `json:"id"`
		Description string `json:"description"`
	}](output); err != nil {
		return nil, fmt.Errorf("parsing beads: %w", err)
	}

	// Close beads whose findings no longer exist
	for _, b := range beads {
		sig := extractSignatureFromDesc(b.Description)
		if sig == "" {
			continue // Can't determine if fixed
		}

		if !currentSigs[sig] {
			// Finding no longer exists - issue is fixed
			if cfg.DryRun {
				br.Messages = append(br.Messages, fmt.Sprintf("Would close: %s (fixed)", b.ID))
				br.Created++ // Reuse Created for closed count
				continue
			}

			if err := closeBead(projectDir, b.ID); err != nil {
				br.Errors++
				br.Messages = append(br.Messages, fmt.Sprintf("Error closing %s: %v", b.ID, err))
				continue
			}

			br.Created++ // Reuse Created for closed count
			if cfg.Verbose {
				br.Messages = append(br.Messages, fmt.Sprintf("Closed %s (fixed)", b.ID))
			}
		}
	}

	return br, nil
}

// closeBead closes a bead by ID in projectDir (process CWD when empty).
func closeBead(projectDir, id string) error {
	_, err := bv.RunProjectBdContext(context.Background(), projectDir, "close", id)
	if err != nil {
		return fmt.Errorf("br close failed: %w", err)
	}
	return nil
}
