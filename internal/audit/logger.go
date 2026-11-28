package audit

import (
	"bufio"
	"bytes"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/Dicklesworthstone/ntm/internal/privacy"
	"github.com/Dicklesworthstone/ntm/internal/redaction"
)

// EventType represents the type of audit event
type EventType string

const (
	EventTypeCommand     EventType = "command"
	EventTypeSpawn       EventType = "spawn"
	EventTypeSend        EventType = "send"
	EventTypeResponse    EventType = "response"
	EventTypeError       EventType = "error"
	EventTypeStateChange EventType = "state_change"
)

// Actor represents who performed the action
type Actor string

const (
	ActorUser   Actor = "user"
	ActorAgent  Actor = "agent"
	ActorSystem Actor = "system"
)

// AuditEntry represents a single audit log entry
type AuditEntry struct {
	Timestamp   time.Time              `json:"timestamp"`
	SessionID   string                 `json:"session_id"`
	EventType   EventType              `json:"event_type"`
	Actor       Actor                  `json:"actor"`
	Target      string                 `json:"target"`
	Payload     map[string]interface{} `json:"payload"`
	Metadata    map[string]interface{} `json:"metadata"`
	PrevHash    string                 `json:"prev_hash,omitempty"`
	Checksum    string                 `json:"checksum"`
	SequenceNum uint64                 `json:"sequence_num"`
}

// AuditLogger provides append-only audit logging with tamper evidence
type AuditLogger struct {
	sessionID     string
	file          *os.File
	writer        *bufio.Writer
	mutex         sync.Mutex
	lastHash      string
	sequenceNum   uint64
	bufferSize    int
	flushInterval time.Duration
	closed        bool
	flushTimer    *time.Timer

	// Buffering settings
	entriesWritten int
	lastFlush      time.Time
}

// LoggerConfig holds configuration for the audit logger
type LoggerConfig struct {
	SessionID     string
	BufferSize    int           // Number of entries to buffer before flush
	FlushInterval time.Duration // Maximum time between flushes
}

var (
	redactionMu     sync.RWMutex
	redactionCfg    redaction.Config
	redactionCfgSet bool

	loggerMu        sync.Mutex
	loggerCache     = map[string]*AuditLogger{}
	lastAccess      = map[string]time.Time{}
	cleanupStop     chan struct{}
	errLoggerClosed = errors.New("audit logger is closed")
)

func startCleanupLoopLocked() {
	if cleanupStop != nil {
		return
	}
	stopCh := make(chan struct{})
	cleanupStop = stopCh
	go func() {
		ticker := time.NewTicker(10 * time.Minute)
		defer ticker.Stop()
		for {
			select {
			case <-stopCh:
				return
			case <-ticker.C:
				cleanupLoggerCache()
			}
		}
	}()
}

func stopCleanupLoopLocked() {
	if cleanupStop != nil {
		close(cleanupStop)
		cleanupStop = nil
	}
}

func cleanupLoggerCache() {
	loggerMu.Lock()
	defer loggerMu.Unlock()

	now := time.Now()
	for sessionID, lastUsed := range lastAccess {
		if now.Sub(lastUsed) > 30*time.Minute {
			if logger, ok := loggerCache[sessionID]; ok {
				_ = logger.Close()
				delete(loggerCache, sessionID)
				delete(lastAccess, sessionID)
			}
		}
	}
	if len(loggerCache) == 0 {
		stopCleanupLoopLocked()
	}
}

// SetRedactionConfig sets the redaction config for audit payloads.
// Audit logs always redact when redaction is enabled.
func SetRedactionConfig(cfg *redaction.Config) {
	redactionMu.Lock()
	defer redactionMu.Unlock()
	if cfg == nil {
		redactionCfgSet = false
		redactionCfg = redaction.Config{}
		return
	}
	// bd-pmdpn: deep-copy reference-typed fields so a caller
	// mutating cfg after Set cannot reach into stored state.
	redactionCfg = cfg.DeepCopy()
	redactionCfgSet = true
}

// NewCorrelationID returns a unique correlation ID for command tracing.
func NewCorrelationID() string {
	ms := time.Now().UnixMilli()
	b := make([]byte, 4)
	_, _ = rand.Read(b)
	return fmt.Sprintf("cmd-%d-%x", ms, b)
}

// LogEvent writes an audit event. It is safe to ignore returned errors.
func LogEvent(session string, eventType EventType, actor Actor, target string, payload, metadata map[string]interface{}) error {
	if shouldSkipAudit(session) {
		return nil
	}

	entry := AuditEntry{
		EventType: eventType,
		Actor:     actor,
		Target:    target,
		Payload:   sanitizeMap(payload),
		Metadata:  sanitizeMap(metadata),
	}

	// Retry once if the cached logger was concurrently evicted and closed by
	// cleanupLoggerCache() or CloseAll() between lookup and Log().
	for attempt := 0; attempt < 2; attempt++ {
		logger, err := getLoggerForSession(session)
		if err != nil {
			return err
		}
		err = logger.Log(entry)
		if !errors.Is(err, errLoggerClosed) {
			return err
		}
	}
	return errLoggerClosed
}

// CloseAll closes any cached audit loggers.
func CloseAll() error {
	loggerMu.Lock()
	defer loggerMu.Unlock()
	stopCleanupLoopLocked()
	var firstErr error
	for key, logger := range loggerCache {
		if logger == nil {
			delete(loggerCache, key)
			continue
		}
		if err := logger.Close(); err != nil && firstErr == nil {
			firstErr = err
		}
		delete(loggerCache, key)
		delete(lastAccess, key)
	}
	return firstErr
}

func shouldSkipAudit(session string) bool {
	if os.Getenv("NTM_TEST_MODE") != "" || os.Getenv("NTM_E2E") != "" {
		return true
	}
	if strings.HasSuffix(os.Args[0], ".test") {
		return true
	}
	if session != "" {
		if err := privacy.GetDefaultManager().CanPersist(session, privacy.OpEventLog); err != nil {
			return true
		}
	}
	return false
}

func getLoggerForSession(session string) (*AuditLogger, error) {
	sessionID := strings.TrimSpace(session)
	if sessionID == "" {
		sessionID = "global"
	}

	loggerMu.Lock()
	defer loggerMu.Unlock()

	lastAccess[sessionID] = time.Now()
	if logger := loggerCache[sessionID]; logger != nil {
		return logger, nil
	}

	cfg := &LoggerConfig{
		SessionID:     sessionID,
		BufferSize:    1,
		FlushInterval: 2 * time.Second,
	}
	logger, err := NewAuditLogger(cfg)
	if err != nil {
		return nil, err
	}
	loggerCache[sessionID] = logger
	startCleanupLoopLocked()
	return logger, nil
}

func sanitizeMap(input map[string]interface{}) map[string]interface{} {
	if input == nil {
		return nil
	}
	out := make(map[string]interface{}, len(input))
	for k, v := range input {
		out[k] = sanitizeValue(v)
	}
	return out
}

func sanitizeValue(value interface{}) interface{} {
	switch v := value.(type) {
	case string:
		return redactString(v)
	case []string:
		out := make([]string, len(v))
		for i, item := range v {
			out[i] = redactString(item)
		}
		return out
	case []interface{}:
		out := make([]interface{}, len(v))
		for i, item := range v {
			out[i] = sanitizeValue(item)
		}
		return out
	case map[string]interface{}:
		return sanitizeMap(v)
	default:
		return value
	}
}

func redactString(value string) string {
	cfg := getRedactionConfig()
	if cfg.Mode == redaction.ModeOff {
		return value
	}
	cfg.Mode = redaction.ModeRedact
	result := redaction.ScanAndRedact(value, cfg)
	return result.Output
}

func getRedactionConfig() redaction.Config {
	redactionMu.RLock()
	defer redactionMu.RUnlock()
	if redactionCfgSet {
		// bd-ijgum: bd-pmdpn extracted DeepCopy and applied it to the
		// Get path in checkpoint/events/history/session/serve, but the
		// audit getter was overlooked and still returned redactionCfg
		// directly — value-copying Mode but aliasing the reference-typed
		// Allowlist / ExtraPatterns / DisabledCategories. Return a
		// deep copy so the symmetric-Set/Get DeepCopy invariant holds
		// for audit too.
		return redactionCfg.DeepCopy()
	}
	return redaction.Config{Mode: redaction.ModeRedact}
}

// DefaultConfig returns a sensible default configuration
func DefaultConfig(sessionID string) *LoggerConfig {
	return &LoggerConfig{
		SessionID:     sessionID,
		BufferSize:    10,              // Flush every 10 entries
		FlushInterval: 5 * time.Second, // Or every 5 seconds
	}
}

// auditWriterID identifies the writer that owns an audit file. Each OS
// process gets its own chain, so the PID is the natural discriminator: a
// recycled PID can only reopen a file the original owner has already closed,
// and the reopening process then continues that chain correctly because
// loadLastHash re-reads the tail.
func auditWriterID() string {
	return strconv.Itoa(os.Getpid())
}

// Dir returns the directory holding audit JSONL logs.
//
// It follows the XDG Base Directory spec (XDG_DATA_HOME, falling back to
// ~/.local/share) so that every ntm data artifact lands in the same tree —
// isolating XDG_DATA_HOME must isolate audit logs too, exactly as it already
// does for resilience manifests and monitor logs (issue #292). A relative
// XDG_DATA_HOME is ignored per the spec.
func Dir() string {
	dataDir := os.Getenv("XDG_DATA_HOME")
	if !filepath.IsAbs(dataDir) {
		home, err := os.UserHomeDir()
		if err != nil {
			return filepath.Join(os.TempDir(), "ntm", "audit")
		}
		dataDir = filepath.Join(home, ".local", "share")
	}
	return filepath.Join(dataDir, "ntm", "audit")
}

// NewAuditLogger creates a new audit logger for the specified session
func NewAuditLogger(config *LoggerConfig) (*AuditLogger, error) {
	if config == nil {
		config = DefaultConfig("")
	}
	if strings.ContainsAny(config.SessionID, "/\\\x00") || strings.Contains(config.SessionID, "..") {
		return nil, fmt.Errorf("invalid audit session ID %q: path separators and traversal sequences are not allowed", config.SessionID)
	}
	bufferSize := config.BufferSize
	if bufferSize <= 0 {
		bufferSize = 10
	}
	flushInterval := config.FlushInterval
	if flushInterval <= 0 {
		flushInterval = 5 * time.Second
	}

	auditDir := Dir()
	if err := os.MkdirAll(auditDir, 0700); err != nil {
		return nil, fmt.Errorf("failed to create audit directory: %w", err)
	}

	// Create log file with session, writer discriminator, and date.
	//
	// Every ntm process logs into its session's file, and each one keeps its
	// own in-memory hash-chain state (lastHash/sequenceNum read once at open).
	// Sharing one file therefore forked the chain: two processes both read
	// seq=N/hash=H and both appended seq=N+1 with prev=H, so VerifyIntegrity
	// hard-failed on "sequence number mismatch" after any concurrent
	// invocation — leaving tamper-evidence permanently red and making real
	// tampering indistinguishable from normal use (bd-fresh-eyes-audit .21).
	//
	// A hash chain requires a single writer by construction, so each process
	// now owns its own file and its own sound chain. O_APPEND never provided
	// the "exclusive locking intent" the previous comment claimed, and a lock
	// could not have fixed it anyway: entries are buffered, so the chain's
	// read-modify-write spans until flush, and holding a lock that long would
	// serialize whole segments (BufferSize is 1000 in the perf test).
	//
	// The discriminator goes BEFORE the date so readers keep working
	// unchanged: query.go matches sessions with HasPrefix(session+"-") and
	// extracts the date from the last 10 characters of the name.
	now := time.Now()
	filename := fmt.Sprintf("%s-%s-%s.jsonl", config.SessionID, auditWriterID(), now.Format("2006-01-02"))
	filepath := filepath.Join(auditDir, filename)

	// Open in append mode. Only this process writes this file.
	file, err := os.OpenFile(filepath, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0600)
	if err != nil {
		return nil, fmt.Errorf("failed to open audit log file: %w", err)
	}

	logger := &AuditLogger{
		sessionID:     config.SessionID,
		file:          file,
		writer:        bufio.NewWriter(file),
		bufferSize:    bufferSize,
		flushInterval: flushInterval,
		lastFlush:     time.Now(),
	}

	// Load the last hash from the file if it exists
	if err := logger.loadLastHash(); err != nil {
		file.Close()
		return nil, fmt.Errorf("failed to load last hash: %w", err)
	}

	// Start flush timer
	logger.startFlushTimer()

	return logger, nil
}

// loadLastHash reads the last entry from the file to get the previous hash
func (al *AuditLogger) loadLastHash() error {
	// Get file info to check if file has content
	info, err := al.file.Stat()
	if err != nil {
		return fmt.Errorf("failed to stat audit log file: %w", err)
	}

	// If file is empty, nothing to load
	if info.Size() == 0 {
		return nil
	}

	// Read the last entry efficiently
	lastEntry, err := al.readLastEntry(info.Size())
	if err != nil {
		return fmt.Errorf("failed to read last entry: %w", err)
	}

	if lastEntry != nil && lastEntry.Checksum != "" {
		al.lastHash = lastEntry.Checksum
		al.sequenceNum = lastEntry.SequenceNum
	}

	return nil
}

// readLastEntry reads the last valid JSON entry from the file by scanning backwards
func (al *AuditLogger) readLastEntry(fileSize int64) (*AuditEntry, error) {
	// We need to read the file, but our main file handle is write-only
	readFile, err := os.Open(al.file.Name())
	if err != nil {
		return nil, fmt.Errorf("failed to open audit log for reading: %w", err)
	}
	defer readFile.Close()

	// Scan backwards for newlines
	const bufferSize = 4096
	buf := make([]byte, bufferSize)
	offset := fileSize
	currentEnd := fileSize

	for offset > 0 {
		readSize := int64(bufferSize)
		if offset < readSize {
			readSize = offset
		}
		offset -= readSize

		_, err := readFile.ReadAt(buf[:readSize], offset)
		if err != nil && err != io.EOF {
			return nil, err
		}

		// Scan from end of buffer to find newlines
		for i := int(readSize) - 1; i >= 0; i-- {
			if buf[i] == '\n' {
				// Potential end of a line.
				// If this is the very last byte of file, it's just the terminator of the last line.
				if offset+int64(i) == fileSize-1 {
					currentEnd = fileSize - 1
					continue
				}

				// Found a newline. The line starts after this newline (or at file start).
				lineStart := offset + int64(i) + 1
				lineLen := currentEnd - lineStart

				nextEnd := offset + int64(i)

				// Limit max line size to read
				if lineLen > 10*1024*1024 || lineLen <= 0 {
					currentEnd = nextEnd
					continue
				}

				lineBuf := make([]byte, lineLen)
				if _, err := readFile.ReadAt(lineBuf, lineStart); err != nil && err != io.EOF {
					currentEnd = nextEnd
					continue
				}

				line := strings.TrimSpace(string(lineBuf))
				if line != "" {
					var entry AuditEntry
					if err := json.Unmarshal([]byte(line), &entry); err == nil {
						return &entry, nil
					}
				}

				currentEnd = nextEnd
			}
		}
	}

	// If we reached start of file, try reading the first line
	if currentEnd > 0 {
		lineBuf := make([]byte, currentEnd)
		if _, err := readFile.ReadAt(lineBuf, 0); err == nil || err == io.EOF {
			line := strings.TrimSpace(string(lineBuf))
			if line != "" {
				var entry AuditEntry
				if err := json.Unmarshal([]byte(line), &entry); err == nil {
					return &entry, nil
				}
			}
		}
	}

	return nil, nil // No valid entry found
}

// startFlushTimer starts the periodic flush timer
func (al *AuditLogger) startFlushTimer() {
	al.flushTimer = time.AfterFunc(al.flushInterval, func() {
		al.mutex.Lock()
		defer al.mutex.Unlock()
		if !al.closed {
			if err := al.flushUnlocked(); err != nil {
				log.Printf("audit: background flush failed: %v", err)
			}
			al.startFlushTimer() // Restart timer
		}
	})
}

// Log writes an audit entry to the log
func (al *AuditLogger) Log(entry AuditEntry) error {
	al.mutex.Lock()
	defer al.mutex.Unlock()

	if al.closed {
		return errLoggerClosed
	}

	// Fill in missing fields without mutating al.sequenceNum until encoding
	// and buffer writes succeed so a marshal error cannot corrupt the hash chain.
	nextSeq := al.sequenceNum + 1
	entry.Timestamp = time.Now().UTC()
	entry.SessionID = al.sessionID
	entry.PrevHash = al.lastHash
	entry.SequenceNum = nextSeq

	// Calculate hash without the checksum field
	entryForHash := entry
	entryForHash.Checksum = ""
	hashData, err := json.Marshal(entryForHash)
	if err != nil {
		return fmt.Errorf("failed to marshal entry for hashing: %w", err)
	}

	hash := sha256.Sum256(hashData)
	entry.Checksum = hex.EncodeToString(hash[:])

	// Re-marshal with checksum
	entryData, err := json.Marshal(entry)
	if err != nil {
		return fmt.Errorf("failed to marshal final audit entry: %w", err)
	}

	// Write to buffer
	if _, err := al.writer.Write(entryData); err != nil {
		return fmt.Errorf("failed to write audit entry: %w", err)
	}
	if _, err := al.writer.WriteString("\n"); err != nil {
		return fmt.Errorf("failed to write newline: %w", err)
	}

	// Commit hash-chain state only after the record has been serialized and buffered.
	al.sequenceNum = nextSeq
	al.lastHash = entry.Checksum
	al.entriesWritten++

	// Flush if buffer is full
	if al.entriesWritten >= al.bufferSize {
		if err := al.flushUnlocked(); err != nil {
			return fmt.Errorf("failed to flush buffer: %w", err)
		}
	}

	return nil
}

// flushUnlocked flushes the buffer (caller must hold mutex)
func (al *AuditLogger) flushUnlocked() error {
	if err := al.writer.Flush(); err != nil {
		return fmt.Errorf("failed to flush buffer: %w", err)
	}
	if err := al.file.Sync(); err != nil {
		return fmt.Errorf("failed to sync file: %w", err)
	}
	al.entriesWritten = 0
	al.lastFlush = time.Now()
	return nil
}

// Close flushes any remaining entries and closes the audit log
func (al *AuditLogger) Close() error {
	al.mutex.Lock()
	defer al.mutex.Unlock()

	if al.closed {
		return nil
	}

	al.closed = true

	// Stop flush timer
	if al.flushTimer != nil {
		al.flushTimer.Stop()
	}

	// Flush remaining entries
	if err := al.flushUnlocked(); err != nil {
		// Still close the file even if flush fails
		al.file.Close()
		return fmt.Errorf("failed to flush before close: %w", err)
	}

	// Close file
	if err := al.file.Close(); err != nil {
		return fmt.Errorf("failed to close audit log file: %w", err)
	}

	return nil
}

// VerifyIntegrity verifies the integrity of the audit log
func VerifyIntegrity(logPath string) error {
	file, err := os.Open(logPath)
	if err != nil {
		return fmt.Errorf("failed to open audit log: %w", err)
	}
	defer file.Close()

	scanner := bufio.NewScanner(file)
	// Set max line size for large audit payloads (10MB), start with 64KB
	scanner.Buffer(make([]byte, 64*1024), 10*1024*1024)

	var prevHash string
	var sequenceNum uint64

	for scanner.Scan() {
		line := scanner.Bytes()
		if len(line) == 0 {
			continue
		}

		var entry AuditEntry
		decoder := json.NewDecoder(bytes.NewReader(line))
		decoder.UseNumber()
		if err := decoder.Decode(&entry); err != nil {
			return fmt.Errorf("invalid JSON in audit log: %w", err)
		}
		if err := decoder.Decode(&struct{}{}); err != io.EOF {
			if err == nil {
				return fmt.Errorf("invalid JSON in audit log: trailing JSON value")
			}
			return fmt.Errorf("invalid JSON in audit log: %w", err)
		}

		// Verify sequence number
		sequenceNum++
		if entry.SequenceNum != sequenceNum {
			return fmt.Errorf("sequence number mismatch: expected %d, got %d", sequenceNum, entry.SequenceNum)
		}

		// Verify previous hash
		if entry.PrevHash != prevHash {
			return fmt.Errorf("hash chain broken at sequence %d", sequenceNum)
		}

		// Verify checksum
		entryForHash := entry
		entryForHash.Checksum = ""
		hashData, err := json.Marshal(entryForHash)
		if err != nil {
			return fmt.Errorf("failed to marshal entry for verification: %w", err)
		}

		hash := sha256.Sum256(hashData)
		expectedChecksum := hex.EncodeToString(hash[:])

		if entry.Checksum != expectedChecksum {
			return fmt.Errorf("checksum mismatch at sequence %d", sequenceNum)
		}

		prevHash = entry.Checksum
	}

	return scanner.Err()
}
