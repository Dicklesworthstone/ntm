// Package context provides context window monitoring for AI agent orchestration.
// history.go implements rotation history and audit logging.
package context

import (
	"bufio"
	"crypto/rand"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/Dicklesworthstone/ntm/internal/util"
)

const (
	rotationHistoryDir  = "rotation_history"
	rotationHistoryFile = "rotations.jsonl"
)

var (
	// historyMu provides goroutine safety for history operations
	historyMu sync.Mutex
)

// RotationRecord contains detailed information about a rotation event for audit/analysis.
type RotationRecord struct {
	ID        string    `json:"id"`        // Unique ID for the record
	Timestamp time.Time `json:"timestamp"` // When rotation occurred

	// Session and Agent Info
	SessionName string `json:"session_name"`
	AgentID     string `json:"agent_id"`
	NewAgentID  string `json:"new_agent_id,omitempty"`
	NewPaneID   string `json:"new_pane_id,omitempty"`
	AgentType   string `json:"agent_type"`
	Profile     string `json:"profile,omitempty"` // Profile/persona name if any

	// Context state before rotation
	ContextBefore    float64 `json:"context_before_percent"` // Usage % before
	EstimationMethod string  `json:"estimation_method"`      // How usage was estimated

	// Compaction attempt
	CompactionTried  bool   `json:"compaction_tried"`
	CompactionResult string `json:"compaction_result,omitempty"` // "success", "failed", "skipped"
	CompactionMethod string `json:"compaction_method,omitempty"` // "builtin", "summarize", etc.

	// Rotation result
	Method RotationMethod `json:"method"` // threshold, manual, etc.
	// Success reports whether a replacement agent took over. An averted
	// request replaced nothing, so it is written with success false; history
	// files from earlier builds may hold averted records with success true.
	// Readers must test Averted before Success (see RotationFailed).
	Success bool `json:"success"`
	// Averted marks a rotation request that compaction resolved (decided by
	// RotationAvertedByCompaction): the rotation was due, compaction brought
	// context below the rotation threshold, so no replacement agent was
	// started and the original conversation was kept. It is not a rotation of
	// the pane, and not a failed one.
	Averted       bool    `json:"averted,omitempty"`
	FailureReason string  `json:"failure_reason,omitempty"`
	SummaryTokens int     `json:"summary_tokens"`
	ContextAfter  float64 `json:"context_after_percent"` // Usage % after (should be ~0)

	// Duration
	DurationMs int64 `json:"duration_ms"`
}

// RotationHistoryStore provides persistent storage for rotation records.
type RotationHistoryStore struct {
	storagePath string
}

// NewRotationHistoryStore creates a new history store with default storage path.
func NewRotationHistoryStore() *RotationHistoryStore {
	return &RotationHistoryStore{
		storagePath: defaultRotationHistoryPath(),
	}
}

// defaultRotationHistoryPath returns the path to the rotation history file.
// Uses ~/.ntm/rotation_history/rotations.jsonl
func defaultRotationHistoryPath() string {
	ntmDir, err := util.NTMDir()
	if err != nil {
		return filepath.Join(os.TempDir(), "ntm", rotationHistoryDir, rotationHistoryFile)
	}
	return filepath.Join(ntmDir, rotationHistoryDir, rotationHistoryFile)
}

// StoragePath returns the path to the rotation history file.
func (s *RotationHistoryStore) StoragePath() string {
	return s.storagePath
}

// Append adds a rotation record to the history file.
func (s *RotationHistoryStore) Append(record *RotationRecord) error {
	historyMu.Lock()
	defer historyMu.Unlock()

	// Ensure directory exists
	if err := os.MkdirAll(filepath.Dir(s.storagePath), 0755); err != nil {
		return fmt.Errorf("creating history directory: %w", err)
	}

	f, err := os.OpenFile(s.storagePath, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0600)
	if err != nil {
		return fmt.Errorf("opening history file: %w", err)
	}
	defer f.Close()

	data, err := json.Marshal(record)
	if err != nil {
		return fmt.Errorf("marshaling record: %w", err)
	}

	// Write line with newline atomically
	_, err = f.Write(append(data, '\n'))
	return err
}

// ReadAll reads all rotation records from the history file.
func (s *RotationHistoryStore) ReadAll() ([]RotationRecord, error) {
	historyMu.Lock()
	defer historyMu.Unlock()

	return s.readAllLocked()
}

// readAllLocked reads all records (caller must hold lock)
func (s *RotationHistoryStore) readAllLocked() ([]RotationRecord, error) {
	f, err := os.Open(s.storagePath)
	if err != nil {
		if os.IsNotExist(err) {
			return []RotationRecord{}, nil
		}
		return nil, err
	}
	defer f.Close()

	var records []RotationRecord
	scanner := bufio.NewScanner(f)
	scanner.Buffer(make([]byte, 64*1024), 5*1024*1024)

	for scanner.Scan() {
		var record RotationRecord
		if err := json.Unmarshal(scanner.Bytes(), &record); err != nil {
			// Skip malformed lines
			continue
		}
		records = append(records, record)
	}

	if err := scanner.Err(); err != nil {
		return records, err
	}

	return records, nil
}

// ReadRecent reads the last n rotation records.
func (s *RotationHistoryStore) ReadRecent(n int) ([]RotationRecord, error) {
	historyMu.Lock()
	defer historyMu.Unlock()

	if n <= 0 {
		return []RotationRecord{}, nil
	}

	f, err := os.Open(s.storagePath)
	if err != nil {
		if os.IsNotExist(err) {
			return []RotationRecord{}, nil
		}
		return nil, err
	}
	defer f.Close()

	stat, err := f.Stat()
	if err != nil {
		return nil, err
	}
	fileSize := stat.Size()

	if fileSize == 0 {
		return []RotationRecord{}, nil
	}

	// Scan backwards for newlines
	const bufferSize = 4096
	buf := make([]byte, bufferSize)
	offset := fileSize
	newlinesFound := 0

	for offset > 0 {
		readSize := int64(bufferSize)
		if offset < readSize {
			readSize = offset
		}
		offset -= readSize

		_, err := f.ReadAt(buf[:readSize], offset)
		if err != nil && err != io.EOF {
			return nil, err
		}

		for i := int(readSize) - 1; i >= 0; i-- {
			if buf[i] == '\n' {
				// Ignore newline at the very end of file
				if offset+int64(i) == fileSize-1 {
					continue
				}
				newlinesFound++
				if newlinesFound >= n {
					// Found start of the Nth line (from end)
					offset += int64(i) + 1
					goto ReadEntries
				}
			}
		}
	}
	// If we got here, we didn't find enough newlines, so we read from start
	offset = 0

ReadEntries:
	if _, err := f.Seek(offset, io.SeekStart); err != nil {
		return nil, err
	}

	var records []RotationRecord
	scanner := bufio.NewScanner(f)
	scanner.Buffer(make([]byte, 64*1024), 5*1024*1024)

	for scanner.Scan() {
		var record RotationRecord
		if err := json.Unmarshal(scanner.Bytes(), &record); err != nil {
			continue
		}
		records = append(records, record)
	}

	if err := scanner.Err(); err != nil {
		return nil, err
	}

	if len(records) > n {
		records = records[len(records)-n:]
	}

	return records, nil
}

// ReadForSession reads rotation records for a specific session.
func (s *RotationHistoryStore) ReadForSession(session string) ([]RotationRecord, error) {
	records, err := s.ReadAll()
	if err != nil {
		return nil, err
	}

	var result []RotationRecord
	for _, r := range records {
		if r.SessionName == session {
			result = append(result, r)
		}
	}
	return result, nil
}

// RotationFailed reports whether the record is a rotation that was attempted
// and failed. An averted request is not a failure, however its Success field
// was written (false now, true by earlier builds).
func (r *RotationRecord) RotationFailed() bool {
	return !r.Averted && !r.Success
}

// ReadFailed reads only failed rotation records.
func (s *RotationHistoryStore) ReadFailed() ([]RotationRecord, error) {
	records, err := s.ReadAll()
	if err != nil {
		return nil, err
	}

	var result []RotationRecord
	for _, r := range records {
		if r.RotationFailed() {
			result = append(result, r)
		}
	}
	return result, nil
}

// Count returns the number of rotation records.
func (s *RotationHistoryStore) Count() (int, error) {
	historyMu.Lock()
	defer historyMu.Unlock()

	f, err := os.Open(s.storagePath)
	if err != nil {
		if os.IsNotExist(err) {
			return 0, nil
		}
		return 0, err
	}
	defer f.Close()

	count := 0
	scanner := bufio.NewScanner(f)
	scanner.Buffer(make([]byte, 64*1024), 5*1024*1024)
	for scanner.Scan() {
		count++
	}

	return count, scanner.Err()
}

// Clear removes all rotation history.
func (s *RotationHistoryStore) Clear() error {
	historyMu.Lock()
	defer historyMu.Unlock()

	err := os.Remove(s.storagePath)
	if os.IsNotExist(err) {
		return nil
	}
	return err
}

// RotationStats contains summary statistics about rotation history.
//
// TotalRotations, SuccessCount, FailureCount, the averages and the by-method
// counts cover rotations that were actually attempted. Requests that compaction
// resolved (Averted records, whatever their Success field) are counted in
// AvertedRotations instead, and appear in the
// compaction counts and in the by-agent-type and by-profile breakdowns, which
// count every recorded rotation request.
type RotationStats struct {
	TotalRotations   int     `json:"total_rotations"`
	SuccessCount     int     `json:"success_count"`
	FailureCount     int     `json:"failure_count"`
	AvertedRotations int     `json:"averted_rotations"`
	UniqueSessions   int     `json:"unique_sessions"`
	AvgContextBefore float64 `json:"avg_context_before_percent"`
	AvgDurationMs    int64   `json:"avg_duration_ms"`
	FileSizeBytes    int64   `json:"file_size_bytes"`

	// By method
	ThresholdRotations int `json:"threshold_rotations"`
	ManualRotations    int `json:"manual_rotations"`

	// Compaction stats: every request where compaction ran first, whether it
	// averted the rotation or the rotation went ahead.
	CompactionAttempts  int `json:"compaction_attempts"`
	CompactionSuccesses int `json:"compaction_successes"`

	// By agent type (rotations and averted requests)
	RotationsByAgentType map[string]int `json:"rotations_by_agent_type"`

	// By profile/persona of the source agent (rotations and averted requests)
	RotationsByProfile map[string]int `json:"rotations_by_profile,omitempty"`
}

// GetStats returns rotation history statistics.
func (s *RotationHistoryStore) GetStats() (*RotationStats, error) {
	records, err := s.ReadAll()
	if err != nil {
		return nil, err
	}

	stats := &RotationStats{
		RotationsByAgentType: make(map[string]int),
		RotationsByProfile:   make(map[string]int),
	}

	sessions := make(map[string]bool)
	var totalContext float64
	var totalDuration int64

	for _, r := range records {
		sessions[r.SessionName] = true

		if r.Averted {
			stats.AvertedRotations++
		} else {
			stats.TotalRotations++
			if r.Success {
				stats.SuccessCount++
			} else {
				stats.FailureCount++
			}
			totalContext += r.ContextBefore
			totalDuration += r.DurationMs

			switch r.Method {
			case RotationThresholdExceeded:
				stats.ThresholdRotations++
			case RotationManual:
				stats.ManualRotations++
			}
		}

		if r.CompactionTried {
			stats.CompactionAttempts++
			if r.CompactionResult == "success" {
				stats.CompactionSuccesses++
			}
		}

		if r.AgentType != "" {
			stats.RotationsByAgentType[r.AgentType]++
		}

		if r.Profile != "" {
			stats.RotationsByProfile[r.Profile]++
		}
	}

	stats.UniqueSessions = len(sessions)

	if stats.TotalRotations > 0 {
		stats.AvgContextBefore = totalContext / float64(stats.TotalRotations)
		stats.AvgDurationMs = totalDuration / int64(stats.TotalRotations)
	}

	// Get file size
	if info, err := os.Stat(s.storagePath); err == nil {
		stats.FileSizeBytes = info.Size()
	}

	// Don't return empty profile map
	if len(stats.RotationsByProfile) == 0 {
		stats.RotationsByProfile = nil
	}

	return stats, nil
}

// newRecordID generates a unique, sortable ID for rotation records.
func newRecordID() string {
	ms := time.Now().UnixMilli()
	b := make([]byte, 4)
	_, _ = rand.Read(b) // Error is extremely unlikely; fallback is still unique via timestamp
	return fmt.Sprintf("rot-%d-%x", ms, b)
}

// DefaultRotationHistoryStore is the default global history store.
var DefaultRotationHistoryStore = NewRotationHistoryStore()

// RecordRotation is a convenience function to append a rotation to the default store.
func RecordRotation(record *RotationRecord) error {
	return DefaultRotationHistoryStore.Append(record)
}

// compactionOutcome is the history label for a compaction attempt.
func compactionOutcome(result *CompactionResult) string {
	if result != nil && result.Success {
		return "success"
	}
	return "failed"
}

// compactionUsageBefore is the usage a compaction started from: its own
// measurement, or contextBefore (the usage that triggered the request) when
// it reported none.
func compactionUsageBefore(compaction *CompactionResult, contextBefore float64) float64 {
	if compaction != nil && compaction.UsageBefore > 0 {
		return compaction.UsageBefore
	}
	return contextBefore
}

// RotationAvertedByCompaction reports whether compaction is what resolved a
// rotation request, the condition for recording it as averted. Compaction must
// have met its reduction target and left usage below rotateThreshold, and the
// rotation must have been due when compaction began. A threshold request
// (--if-needed) is due only if usage was at or above rotateThreshold; an
// explicit request, a manual rotation that replaces the agent whatever its
// usage, is due by itself. A pending request is judged against the trigger
// that raised it instead (rotationBars.avertedBy).
// rotateThreshold is a fraction (0.95 = 95%); usages are percentages, and
// contextBefore stands in when the compaction measured no starting usage.
func RotationAvertedByCompaction(compaction *CompactionResult, rotateThreshold, contextBefore float64, explicit bool) bool {
	if rotateThreshold <= 0 {
		return false
	}
	return rotationBars{{RotationTriggerRotateThreshold, rotateThreshold * 100}}.avertedBy(compaction, contextBefore, explicit)
}

// rotationBar is what a rotation request is judged against: a check that
// raised it and the threshold that check crossed, in the units given at
// PendingRotation.Triggers.
type rotationBar struct {
	trigger   RotationTrigger
	threshold float64
}

// rotationBars are all the bars one request is judged against, one per check
// that raised it. Compaction resolves the request only if it resolves every
// bar: a request raised by usage and by session age is still due after any
// compaction, and one raised by usage and by tokens is still due while either
// is still over its threshold.
type rotationBars []rotationBar

// triggerHits returns every check recorded as raising the request: its
// Triggers, or the single Trigger recorded by a build that predates them, or
// none for a request stored before triggers were recorded.
func (p *PendingRotation) triggerHits() []RotationTriggerHit {
	switch {
	case p == nil:
		return nil
	case len(p.Triggers) > 0:
		return p.Triggers
	case p.Trigger != "":
		return []RotationTriggerHit{{Trigger: p.Trigger, Threshold: p.TriggerThreshold}}
	default:
		return nil
	}
}

// requestBars returns the bars a request is judged against: one per recorded
// trigger. A recorded trigger with no usable threshold, or one written by a
// newer build that this build does not know, is judged as usage at or above
// rotateThreshold (a fraction), as is a request with no recorded trigger at
// all: one stored before triggers were recorded, or no request at all (a
// manual rotation).
func (p *PendingRotation) requestBars(rotateThreshold float64) rotationBars {
	fallback := rotationBar{RotationTriggerRotateThreshold, rotateThreshold * 100}
	var bars rotationBars
	for _, hit := range p.triggerHits() {
		bar := fallback
		switch hit.Trigger {
		case RotationTriggerRotateThreshold, RotationTriggerUsagePercent, RotationTriggerTokensAbove:
			if hit.Threshold > 0 {
				bar = rotationBar{hit.Trigger, hit.Threshold}
			}
		case RotationTriggerSessionAge:
			bar = rotationBar{hit.Trigger, hit.Threshold}
		}
		// A fallback with no threshold judges nothing; only a request with
		// no other bar is left with it (see ConfirmRotationContext).
		if bar == fallback && fallback.threshold <= 0 || slices.Contains(bars, bar) {
			continue
		}
		bars = append(bars, bar)
	}
	if len(bars) == 0 {
		return rotationBars{fallback}
	}
	return bars
}

// judgeable reports whether the bars judge anything: a request with no
// recorded trigger while rotate_threshold is zero has nothing to be judged
// against.
func (bs rotationBars) judgeable() bool {
	return len(bs) != 1 || bs[0].trigger != RotationTriggerRotateThreshold || bs[0].threshold > 0
}

// compactionUnresolvable returns why compaction can never resolve a request
// against these bars, or "" when it can. It depends only on the recorded
// triggers.
func (bs rotationBars) compactionUnresolvable() string {
	for _, bar := range bs {
		if why := bar.compactionUnresolvable(); why != "" {
			return why
		}
	}
	return ""
}

// compactionResolves reports whether compaction resolved the request: it
// resolved every bar. why explains the first bar it left unresolved.
func (bs rotationBars) compactionResolves(compaction *CompactionResult) (resolved bool, why string) {
	for _, bar := range bs {
		if resolved, why := bar.compactionResolves(compaction); !resolved {
			return false, why
		}
	}
	return true, ""
}

// avertedBy reports whether compaction is what resolved the request, the
// condition for recording it as averted: compaction resolved every bar, and
// the rotation was due when compaction began. An explicit request (a manual
// rotation) is due by itself; any other is due only if the compaction's
// starting measurement met one of its bars. contextBefore stands in when the
// compaction measured no starting usage.
func (bs rotationBars) avertedBy(compaction *CompactionResult, contextBefore float64, explicit bool) bool {
	if resolved, _ := bs.compactionResolves(compaction); !resolved {
		return false
	}
	if explicit {
		return true
	}
	for _, bar := range bs {
		if due, known := bar.met(compactionUsageBefore(compaction, contextBefore), compaction.TokensBefore); due && known {
			return true
		}
	}
	return false
}

// compactionRefusal returns why confirming this request with compaction is
// refused, or "" when compaction may resolve it. A request raised (also) by
// session age is resolved only by rotating: compaction keeps the same
// conversation and process, so it would rewrite the conversation and still
// leave the rotation due.
func (p *PendingRotation) compactionRefusal() string {
	// rotate_threshold only stands in for a request without a usable
	// trigger, and compaction can resolve that; it plays no part here.
	why := p.requestBars(0).compactionUnresolvable()
	if why == "" {
		return ""
	}
	return fmt.Sprintf("refusing to compact: %s, so the rotation is still due; choose rotate, postpone or ignore", why)
}

// met reports whether a measurement meets the bar, i.e. whether its trigger
// would raise the request on that measurement, comparing as the trigger does.
// known is false when the measurement cannot tell. usagePercent is 0-100;
// tokens is a token count, 0 when not measured.
//
//   - rotate_threshold: usage at or above the threshold percentage.
//   - usage_percent: usage above the threshold percentage.
//   - tokens_above: tokens above the threshold; unknown without a token count.
//   - session_age: unknown. Compaction keeps the same conversation and
//     process, so nothing it measures makes the session younger.
func (b rotationBar) met(usagePercent float64, tokens int64) (met, known bool) {
	switch b.trigger {
	case RotationTriggerUsagePercent:
		return usagePercent > b.threshold, true
	case RotationTriggerTokensAbove:
		if tokens <= 0 {
			return false, false
		}
		return float64(tokens) > b.threshold, true
	case RotationTriggerSessionAge:
		return false, false
	default:
		return usagePercent >= b.threshold, true
	}
}

// compactionUnresolvable returns why compaction can never resolve a request
// against this bar, or "" when it can. A session-age request can only be
// resolved by rotation.
func (b rotationBar) compactionUnresolvable() string {
	if b.trigger == RotationTriggerSessionAge {
		return fmt.Sprintf("compaction does not reset the session age that raised the request (restart_if_session_hours %.4g)", b.threshold)
	}
	return ""
}

// compactionResolves reports whether compaction resolved what raised a
// request: it met its reduction target and what it measured afterwards no
// longer meets the bar. A measurement that cannot tell (a session-age
// request, a token request without a token count) resolves nothing: the
// rotation is still due. why explains an unresolved outcome.
func (b rotationBar) compactionResolves(compaction *CompactionResult) (resolved bool, why string) {
	if compaction == nil || !compaction.Success {
		return false, "compaction did not succeed"
	}
	tokensAfter := int64(0)
	if compaction.TokensBefore > 0 {
		tokensAfter = compaction.TokensAfter
	}
	met, known := b.met(compaction.UsageAfter, tokensAfter)
	switch {
	case known && !met:
		return true, ""
	case b.compactionUnresolvable() != "":
		return false, b.compactionUnresolvable()
	case b.trigger == RotationTriggerTokensAbove && !known:
		return false, fmt.Sprintf("compaction reported no token count to compare with the %.0f-token threshold that raised the request", b.threshold)
	case b.trigger == RotationTriggerTokensAbove:
		return false, fmt.Sprintf("%d tokens are still above the %.0f-token threshold that raised the request", tokensAfter, b.threshold)
	case b.trigger == RotationTriggerUsagePercent:
		return false, fmt.Sprintf("usage %.1f%% is still above the %.1f%% threshold that raised the request", compaction.UsageAfter, b.threshold)
	default:
		return false, fmt.Sprintf("usage %.1f%% is still at or above the rotation threshold %.1f%%", compaction.UsageAfter, b.threshold)
	}
}

// NewAvertedRotationRecord builds the history record for a rotation request
// that compaction resolved without starting a replacement agent; callers
// decide that with RotationAvertedByCompaction. compaction must be the
// successful attempt; its measured before/after usage is recorded.
// contextBefore is the usage that triggered the request, used only when the
// compaction did not report its own starting usage. agentType may be a short
// or long name; it is recorded in the same long form as rotation records.
//
// The record is written with success false: no rotation took place. Builds
// that predate the averted field read only success, and must neither count it
// as a completed rotation nor restart the pane's session-age clock from it.
func NewAvertedRotationRecord(started time.Time, session, agentID, agentType, profile string, method RotationMethod, contextBefore float64, compaction *CompactionResult) *RotationRecord {
	record := &RotationRecord{
		ID:               newRecordID(),
		Timestamp:        started,
		SessionName:      session,
		AgentID:          agentID,
		AgentType:        agentTypeLong(agentType),
		Profile:          strings.TrimSpace(profile),
		ContextBefore:    compactionUsageBefore(compaction, contextBefore),
		EstimationMethod: "token_count",
		CompactionTried:  true,
		CompactionResult: compactionOutcome(compaction),
		Method:           method,
		Success:          false,
		Averted:          true,
		DurationMs:       time.Since(started).Milliseconds(),
	}
	if compaction != nil {
		record.CompactionMethod = string(compaction.Method)
		record.ContextAfter = compaction.UsageAfter
	}
	return record
}

// GetRotationStats is a convenience function to get stats from the default store.
func GetRotationStats() (*RotationStats, error) {
	return DefaultRotationHistoryStore.GetStats()
}

// RotationHistoryStoragePath returns the path to the rotation history file.
func RotationHistoryStoragePath() string {
	return DefaultRotationHistoryStore.StoragePath()
}
