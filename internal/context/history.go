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
// (pending confirmation, coordinator compact-first, --if-needed) is due only
// if usage was at or above rotateThreshold; an explicit request, a manual
// rotation that replaces the agent whatever its usage, is due by itself.
// rotateThreshold is a fraction (0.95 = 95%); usages are percentages, and
// contextBefore stands in when the compaction measured no starting usage.
func RotationAvertedByCompaction(compaction *CompactionResult, rotateThreshold, contextBefore float64, explicit bool) bool {
	if compaction == nil || !compaction.Success || rotateThreshold <= 0 {
		return false
	}
	thresholdPercent := rotateThreshold * 100
	if compaction.UsageAfter >= thresholdPercent {
		return false
	}
	return explicit || compactionUsageBefore(compaction, contextBefore) >= thresholdPercent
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
