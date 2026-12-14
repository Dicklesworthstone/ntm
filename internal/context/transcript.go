// Package context: transcript.go reads ground-truth token usage from an
// agent's own session transcript instead of estimating from scrollback.
//
// Claude Code writes JSONL transcripts under
// ~/.claude/projects/<munged-project-path>/<session-uuid>.jsonl where each
// assistant entry carries message.usage (input_tokens,
// cache_read_input_tokens, cache_creation_input_tokens, output_tokens) and
// message.model. The last assistant entry's usage is the current context
// occupancy.
//
// Codex writes rollout JSONL under ~/.codex/sessions/YYYY/MM/DD/rollout-*.jsonl
// where event_msg entries with payload.type=="token_count" carry
// payload.info.last_token_usage and payload.info.model_context_window, and
// turn_context entries carry payload.model. The first line is a session_meta
// entry whose payload.cwd identifies the working directory.
//
// Antigravity planner responses record the input, cache read and output for
// one turn in brain/<uuid>/.system_generated/logs/transcript.jsonl. A
// checkpoint ends the usefulness of all earlier counts for this session.
//
// Oh My Pi (omp) writes pi-family JSONL under
// ~/.omp/agent/sessions/<safe-path>/<timestamp>_<uuid>.jsonl (profile, XDG,
// and PI_CODING_AGENT_* overrides relocate the store). A padded "title" line
// precedes the "session" header, whose cwd identifies the working directory;
// assistant "message" entries carry message.usage (input, cacheRead,
// cacheWrite, output, totalTokens) with message.provider and message.model.
// Sub-agent transcripts live one directory deeper
// (<timestamp>_<uuid>/<AgentName>.jsonl) and are never attributed to a pane.
// omp also renders the same occupancy live in its composer border, which
// OmpStatusBarUsage reads without any cwd correlation.
package context

import (
	"bytes"
	stdcontext "context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/Dicklesworthstone/ntm/internal/agent"
	"github.com/Dicklesworthstone/ntm/internal/agentsession"
	"github.com/Dicklesworthstone/ntm/internal/alerts"
	"github.com/Dicklesworthstone/ntm/internal/models"
	"github.com/Dicklesworthstone/ntm/internal/tmux"
)

// TranscriptUsage is the last usage record extracted from an agent's own
// session transcript. Tokens is the effective context occupancy after the
// last turn (input + cache_read + cache_creation + output for Claude;
// last_token_usage.total_tokens for Codex; native total for Gemini).
type TranscriptUsage struct {
	Path                string    // transcript file the record came from
	ProviderSessionID   string    // native provider conversation identity
	Model               string    // model reported by the transcript, verbatim
	Tokens              int       // effective context occupancy (tokens)
	InputTokens         int       // uncached input tokens of the last turn
	CacheReadTokens     int       // cache read tokens of the last turn
	CacheCreationTokens int       // cache creation tokens of the last turn
	OutputTokens        int       // output tokens of the last turn
	ContextWindow       int       // model context window if the transcript reports one (Codex), else 0
	WindowEstimated     bool      // display-only model budget, never authorizes an automatic action
	UpdatedAt           time.Time // native accounting timestamp, capped by the file snapshot; zero when unknown
}

// Start with a cheap tail, but allow large assistant/tool records between the
// latest accounting and EOF. Expansion reads only additional bytes and is
// capped independently of total transcript size. One extra byte establishes
// whether the first record crosses the scan boundary.
const (
	transcriptTailWindow = 256 * 1024
	transcriptScanLimit  = 8 * 1024 * 1024
)

// rotationTranscript pins an exact process-bound conversation before the
// summary request is sent. Only new, complete assistant records can supply a
// handoff when terminal scrollback has wrapped or lost its response markers.
// A workspace's newest transcript is never evidence for retiring a pane.
type rotationTranscript struct {
	file         *os.File
	identity     os.FileInfo
	binding      agentsession.Info
	pane         tmux.Pane
	offset       int64
	lineBoundary bool
	discover     func(stdcontext.Context, string, int) *agentsession.Info
}

func openRotationTranscript(ctx stdcontext.Context, pane tmux.Pane, local bool,
	discover func(stdcontext.Context, string, int) *agentsession.Info) *rotationTranscript {
	if ctx == nil || ctx.Err() != nil || !local || pane.PID <= 0 || discover == nil {
		return nil
	}
	switch pane.Type.Canonical() {
	case agent.AgentTypeClaudeCode, agent.AgentTypeCodex, agent.AgentTypeOmp, agent.AgentTypePi:
	default:
		return nil
	}
	probeCtx, cancel := stdcontext.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	binding := discover(probeCtx, string(pane.Type.Canonical()), pane.PID)
	if probeCtx.Err() != nil || binding == nil || binding.Source != agentsession.DiscoverySourceProcessTree ||
		binding.SessionID == "" || !filepath.IsAbs(binding.SourcePath) ||
		binding.Provider != agentsession.ResumeProvider(string(pane.Type.Canonical())) {
		return nil
	}
	// Check before opening too: a replaced path must not block the observer on
	// a FIFO or device. Symlink replacements cannot borrow the pinned inode.
	before, err := os.Lstat(binding.SourcePath)
	if err != nil || !before.Mode().IsRegular() {
		return nil
	}
	file, err := os.Open(binding.SourcePath)
	if err != nil {
		return nil
	}
	info, err := file.Stat()
	if err != nil || !info.Mode().IsRegular() || !os.SameFile(before, info) || probeCtx.Err() != nil {
		_ = file.Close()
		return nil
	}
	boundary := info.Size() == 0
	if info.Size() > 0 {
		var last [1]byte
		if _, err := file.ReadAt(last[:], info.Size()-1); err != nil {
			_ = file.Close()
			return nil
		}
		boundary = last[0] == '\n'
	}
	return &rotationTranscript{file: file, identity: info, binding: *binding,
		pane: pane, offset: info.Size(), lineBoundary: boundary, discover: discover}
}

func (r *rotationTranscript) bound(ctx stdcontext.Context) bool {
	if r == nil || ctx == nil || ctx.Err() != nil {
		return false
	}
	probeCtx, cancel := stdcontext.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	current := r.discover(probeCtx, string(r.pane.Type.Canonical()), r.pane.PID)
	if probeCtx.Err() != nil || current == nil || current.Source != agentsession.DiscoverySourceProcessTree ||
		current.SessionID != r.binding.SessionID || current.Provider != r.binding.Provider ||
		current.SourcePath != r.binding.SourcePath {
		return false
	}
	info, err := os.Lstat(r.binding.SourcePath)
	return err == nil && info.Mode().IsRegular() && os.SameFile(r.identity, info) && info.Size() >= r.offset
}

func (r *rotationTranscript) summary(ctx stdcontext.Context, startMarker, endMarker string) string {
	if r == nil || ctx == nil || ctx.Err() != nil {
		return ""
	}
	info, err := r.file.Stat()
	if err != nil || info.Size() <= r.offset {
		return ""
	}
	// Bound the snapshot independently of transcript size and never read any
	// pre-request record. Incomplete records at either boundary are discarded.
	offset := max(r.offset, info.Size()-transcriptScanLimit)
	data := make([]byte, int(info.Size()-offset))
	if _, err := io.ReadFull(io.NewSectionReader(r.file, offset, int64(len(data))), data); err != nil {
		return ""
	}
	if offset != r.offset || !r.lineBoundary {
		newline := bytes.IndexByte(data, '\n')
		if newline < 0 {
			return ""
		}
		data = data[newline+1:]
	}
	lastNewline := bytes.LastIndexByte(data, '\n')
	if lastNewline < 0 || len(bytes.TrimSpace(data[lastNewline+1:])) != 0 {
		return ""
	}
	data = data[:lastNewline]
	var body string
	for line := range bytes.SplitSeq(data, []byte{'\n'}) {
		if ctx.Err() != nil {
			return ""
		}
		if len(bytes.TrimSpace(line)) == 0 {
			continue
		}
		text, assistant, valid := rotationTranscriptMessage(line, r.binding.Provider)
		if !valid {
			return "" // Corruption cannot make an older response authoritative.
		}
		if assistant {
			// Never assemble markers across messages, user prompts, or tool
			// output. A later assistant response supersedes the earlier one.
			body = completedRotationSummary(text, startMarker, endMarker)
		}
	}
	after, err := r.file.Stat()
	if err != nil || after.Size() != info.Size() || !after.ModTime().Equal(info.ModTime()) || body == "" || !r.bound(ctx) {
		return ""
	}
	return body
}

// rotationTranscriptMessage accepts only native assistant message records.
// In particular, echoed user requests, tool results, and reasoning blocks must
// never authorize a context handoff even when they contain both marker tokens.
func rotationTranscriptMessage(line []byte, provider string) (string, bool, bool) {
	var entry struct {
		Type        string          `json:"type"`
		IsSidechain bool            `json:"isSidechain"`
		Message     json.RawMessage `json:"message"`
		Payload     json.RawMessage `json:"payload"`
	}
	if err := json.Unmarshal(line, &entry); err != nil {
		return "", false, false
	}
	var message struct {
		Type    string          `json:"type"`
		Role    string          `json:"role"`
		Content json.RawMessage `json:"content"`
		Message json.RawMessage `json:"message"`
	}
	textType := "text"
	switch provider {
	case "claude":
		if entry.Type != "assistant" || entry.IsSidechain {
			return "", false, true
		}
		if json.Unmarshal(entry.Message, &message) != nil {
			return "", true, false
		}
	case "omp", "pi":
		if entry.Type != "message" {
			return "", false, true
		}
		if json.Unmarshal(entry.Message, &message) != nil {
			return "", true, false
		}
	case "codex":
		if entry.Type != "response_item" && entry.Type != "event_msg" {
			return "", false, true
		}
		if json.Unmarshal(entry.Payload, &message) != nil {
			return "", false, false
		}
		if entry.Type == "event_msg" && message.Type == "agent_message" {
			var text string
			if json.Unmarshal(message.Message, &text) != nil {
				return "", true, false
			}
			return text, true, true
		}
		if entry.Type != "response_item" || message.Type != "message" {
			return "", false, true
		}
		textType = "output_text"
	default:
		return "", false, true
	}
	if message.Role != "assistant" {
		return "", false, true
	}
	var plain string
	if json.Unmarshal(message.Content, &plain) == nil {
		return plain, true, true
	}
	var blocks []struct {
		Type string `json:"type"`
		Text string `json:"text"`
	}
	if err := json.Unmarshal(message.Content, &blocks); err != nil {
		return "", true, false
	}
	var parts []string
	for _, block := range blocks {
		if block.Type == textType {
			parts = append(parts, block.Text)
		}
	}
	return strings.Join(parts, "\n"), true, true
}

// TranscriptFreshness is the maximum age of a transcript for its usage to be
// considered current (confidence "high").
const TranscriptFreshness = 10 * time.Minute

// transcriptEntry is a permissive union of the Claude, Codex, and omp line
// shapes.
type transcriptEntry struct {
	Type        string `json:"type"`
	Timestamp   string `json:"timestamp"`
	SessionID   string `json:"sessionId"` // Claude Code's native conversation ID
	IsSidechain bool   `json:"isSidechain"`
	// Model is top-level on omp "model_change" lines; Provider and ModelID are
	// top-level on Pi "model_change" lines.
	Provider string `json:"provider"`
	Model    string `json:"model"`
	ModelID  string `json:"modelId"`
	Message  struct {
		Role     string `json:"role"`
		Provider string `json:"provider"`
		Model    string `json:"model"`
		Usage    *struct {
			InputTokens              int `json:"input_tokens"`
			CacheCreationInputTokens int `json:"cache_creation_input_tokens"`
			CacheReadInputTokens     int `json:"cache_read_input_tokens"`
			OutputTokens             int `json:"output_tokens"`
			// omp (pi-family) spelling.
			Input       int `json:"input"`
			CacheRead   int `json:"cacheRead"`
			CacheWrite  int `json:"cacheWrite"`
			Output      int `json:"output"`
			TotalTokens int `json:"totalTokens"`
		} `json:"usage"`
	} `json:"message"`
	Payload struct {
		Type         string `json:"type"`
		Model        string `json:"model"`
		Cwd          string `json:"cwd"`
		ThreadSource string `json:"thread_source"`
		Info         *struct {
			LastTokenUsage *struct {
				InputTokens           int `json:"input_tokens"`
				CachedInputTokens     int `json:"cached_input_tokens"`
				CacheWriteInputTokens int `json:"cache_write_input_tokens"`
				OutputTokens          int `json:"output_tokens"`
				TotalTokens           int `json:"total_tokens"`
			} `json:"last_token_usage"`
			ModelContextWindow int `json:"model_context_window"`
		} `json:"info"`
	} `json:"payload"`
}

// ReadLatestTranscriptUsage returns the current provider-native usage record.
// Claude/Codex/omp use a bounded JSONL tail. Gemini JSON conversations and
// JSONL journals require bounded history replay to honor rewinds/replacements;
// unchanged snapshots are cached without retaining conversation content.
// Returns (nil, nil) when there is no attributable usage record.
func ReadLatestTranscriptUsage(path string) (*TranscriptUsage, error) {
	// A provider log, unlike the open directory or database, is a second
	// lookup by name. Do not follow a link to a sibling conversation or
	// open a special file when resolving that log.
	agyID := antigravityLogID(path)
	if agyID != "" && !regularAntigravityLog(path) {
		return nil, fmt.Errorf("invalid Antigravity transcript path")
	}
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()

	info, err := f.Stat()
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() {
		return nil, fmt.Errorf("transcript must be a regular file")
	}
	var usage *TranscriptUsage
	if agyID != "" {
		usage, err = readTranscriptTail(f, info.Size(), parseAntigravityUsage)
		if usage != nil {
			usage.ProviderSessionID = agyID
			// Antigravity does not report a model window. The registry's
			// provisional Neon budget is useful for display only.
			usage.WindowEstimated = !models.HasConfiguredLimit(usage.Model)
		}
	} else if gemini, handled, geminiErr := readGeminiTranscriptUsage(f, info, path); handled || geminiErr != nil {
		return gemini, geminiErr
	} else {
		usage, err = readNativeTranscriptTail(f, info.Size())
	}
	if err != nil {
		return nil, err
	}
	if agyID != "" {
		current, statErr := os.Lstat(path)
		if statErr != nil || !os.SameFile(info, current) || !regularAntigravityLog(path) {
			return nil, fmt.Errorf("Antigravity transcript changed during accounting read")
		}
	}
	after, err := f.Stat()
	if err != nil {
		return nil, err
	}
	if after.Size() != info.Size() || !after.ModTime().Equal(info.ModTime()) {
		return nil, fmt.Errorf("transcript changed during accounting read")
	}
	if usage == nil {
		return nil, nil
	}
	usage.Path = path
	// Progress and tool-output writes do not refresh an earlier token count.
	// Missing/invalid native timestamps stay unknown rather than borrowing
	// the mtime of unrelated data. Never claim evidence newer than this file.
	if usage.UpdatedAt.After(info.ModTime()) {
		usage.UpdatedAt = info.ModTime()
	}
	return usage, nil
}

// readNativeTranscriptTail searches complete JSONL records within a fixed
// snapshot. It neither chases appends nor rereads overlapping windows. A model
// declaration can precede a large tool result, so expand until both the latest
// usage and its preceding model are found, or the bounded history is exhausted.
func readNativeTranscriptTail(src io.ReaderAt, size int64) (*TranscriptUsage, error) {
	return readTranscriptTail(src, size, parseLastUsage)
}

func readTranscriptTail(src io.ReaderAt, size int64, parse func([]byte) (*TranscriptUsage, bool)) (*TranscriptUsage, error) {
	if size < 0 {
		return nil, fmt.Errorf("invalid transcript snapshot size")
	}
	var buf []byte
	for window := int64(transcriptTailWindow); ; window = min(window*2, transcriptScanLimit) {
		length := min(size, window+1)
		offset := size - length
		expanded := make([]byte, int(length))
		added := len(expanded) - len(buf)
		copy(expanded[added:], buf)
		if _, err := io.ReadFull(io.NewSectionReader(src, offset, int64(added)), expanded[:added]); err != nil {
			return nil, fmt.Errorf("read transcript snapshot: %w", err)
		}
		buf = expanded
		complete := buf
		if offset > 0 {
			// buf includes the byte immediately before the nominal window.
			// If it is a newline, the first complete record is preserved.
			if newline := bytes.IndexByte(complete, '\n'); newline >= 0 {
				complete = complete[newline+1:]
			} else {
				complete = nil
			}
		}
		usage, mayLookBack := parse(complete)
		if !mayLookBack || (usage != nil && usage.Model != "") || offset == 0 || window == transcriptScanLimit {
			return usage, nil
		}
	}
}

func antigravityLogID(path string) string {
	if filepath.Base(path) != "transcript.jsonl" {
		return ""
	}
	dir := filepath.Dir(path)
	for _, component := range []string{"logs", ".system_generated"} {
		if filepath.Base(dir) != component {
			return ""
		}
		dir = filepath.Dir(dir)
	}
	if filepath.Base(filepath.Dir(dir)) != "brain" {
		return ""
	}
	return filepath.Base(dir)
}

func regularAntigravityLog(path string) bool {
	info, err := os.Lstat(path)
	if err != nil || !info.Mode().IsRegular() {
		return false
	}
	// logs, .system_generated, the conversation UUID, and brain.
	for range 4 {
		path = filepath.Dir(path)
		info, err = os.Lstat(path)
		if err != nil || !info.IsDir() {
			return false
		}
	}
	return true
}

// Only the newest completed model turn can describe occupancy. In particular
// CHECKPOINT can itself carry nonzero counters from before compaction.
func parseAntigravityUsage(buf []byte) (*TranscriptUsage, bool) {
	for len(buf) > 0 {
		i := bytes.LastIndexByte(buf, '\n')
		line := bytes.TrimSpace(buf[i+1:])
		buf = buf[:max(i, 0)]
		if len(line) == 0 {
			continue
		}
		var record struct {
			Type      string `json:"type"`
			Source    string `json:"source"`
			Status    string `json:"status"`
			Model     string `json:"model"`
			CreatedAt string `json:"created_at"`
			Input     *int   `json:"input_tokens"`
			CacheRead int    `json:"cache_read_tokens"`
			Output    int    `json:"output_tokens"`
		}
		if json.Unmarshal(line, &record) != nil || record.Type == "" || record.Type == "CHECKPOINT" {
			return nil, false
		}
		if record.Type != "PLANNER_RESPONSE" {
			continue
		}
		if record.Source != "MODEL" || record.Status != "DONE" || record.Input == nil || strings.TrimSpace(record.Model) == "" {
			return nil, false
		}
		at, err := time.Parse(time.RFC3339Nano, record.CreatedAt)
		total, ok := transcriptTokenTotal(0, *record.Input, record.CacheRead, record.Output)
		if err != nil || !ok || total == 0 {
			return nil, false
		}
		return &TranscriptUsage{
			Model: record.Model, UpdatedAt: at, Tokens: total,
			InputTokens: *record.Input, CacheReadTokens: record.CacheRead, OutputTokens: record.Output,
		}, false
	}
	return nil, true
}

// parseLastUsage scans JSONL content and returns the last usage-bearing
// record, with its preceding model. The second result permits looking farther
// back only when no corruption or history-rewrite barrier was encountered.
// Native compaction/branch records invalidate old accounting; their pre-counts
// and projected after-counts are not a new provider measurement. A model switch
// also invalidates the preceding model's window and occupancy until fresh usage.
func parseLastUsage(buf []byte) (*TranscriptUsage, bool) {
	var last *TranscriptUsage
	lastModel := ""
	unresolvedModel := false
	mayLookBack := true
	invalidate := func() {
		last = nil
		lastModel = ""
		unresolvedModel = false
		mayLookBack = false
	}

	for _, line := range bytes.Split(buf, []byte("\n")) {
		line = bytes.TrimSpace(line)
		if len(line) == 0 {
			continue
		}
		// Decode a minimal discriminator first. Valid unknown records may
		// use message/payload fields with other shapes and must not be
		// confused with accounting. String mentions of reset markers are
		// not barriers, while escaped JSON discriminator spellings still are.
		var header struct {
			Type    string `json:"type"`
			Subtype string `json:"subtype"`
		}
		if line[0] != '{' || json.Unmarshal(line, &header) != nil {
			invalidate()
			continue
		}
		if (header.Type == "system" && header.Subtype == "compact_boundary") ||
			header.Type == "compacted" || header.Type == "compaction" || header.Type == "branch_summary" {
			invalidate()
			continue
		}
		switch header.Type {
		case "assistant", "message", "model_change", "turn_context":
		case "event_msg":
			var event struct {
				Payload struct {
					Type string `json:"type"`
				} `json:"payload"`
			}
			if json.Unmarshal(line, &event) != nil || event.Payload.Type == "thread_rolled_back" {
				invalidate()
				continue
			}
			if event.Payload.Type != "token_count" {
				continue
			}
		default:
			continue
		}

		var e transcriptEntry
		if err := json.Unmarshal(line, &e); err != nil {
			invalidate()
			continue
		}
		if e.Type == "assistant" && e.IsSidechain {
			continue // A subagent's accounting does not measure the main conversation.
		}

		declaredModel := ""
		if (e.Type == "assistant" || (e.Type == "message" && e.Message.Role == "assistant")) && e.Message.Model != "" {
			declaredModel = ompQualifiedModel(e.Message.Provider, e.Message.Model)
		} else if e.Type == "turn_context" && e.Payload.Model != "" {
			declaredModel = e.Payload.Model
		} else if e.Type == "model_change" {
			if e.Model != "" {
				declaredModel = ompQualifiedModel(e.Provider, e.Model)
			} else if e.ModelID != "" {
				declaredModel = ompQualifiedModel(e.Provider, e.ModelID)
			}
		}
		if declaredModel != "" {
			if last != nil {
				if last.Model == "" {
					// Its preceding declaration may be outside the fast tail.
					// Expand the scan before trusting its window or occupancy.
					unresolvedModel = true
				} else if !strings.EqualFold(last.Model, declaredModel) {
					invalidate()
				}
			}
			lastModel = declaredModel
		}

		switch {
		case e.Type == "message" && e.Message.Role == "assistant" && e.Message.Usage != nil:
			// omp shape: input excludes cache reads/writes; totalTokens is
			// their sum with output. Aborted turns record all-zero usage and
			// must not mask the previous real reading.
			u := e.Message.Usage
			total, valid := transcriptTokenTotal(u.TotalTokens, u.Input, u.CacheRead, u.CacheWrite, u.Output)
			if !valid {
				invalidate()
				continue
			}
			if total == 0 {
				continue
			}
			last = &TranscriptUsage{
				Model:               ompQualifiedModel(e.Message.Provider, e.Message.Model),
				Tokens:              total,
				InputTokens:         u.Input,
				CacheReadTokens:     u.CacheRead,
				CacheCreationTokens: u.CacheWrite,
				OutputTokens:        u.Output,
			}
		case e.Type == "assistant" && e.Message.Usage != nil:
			// Claude Code shape.
			u := e.Message.Usage
			total, valid := transcriptTokenTotal(0, u.InputTokens, u.CacheReadInputTokens, u.CacheCreationInputTokens, u.OutputTokens)
			if !valid || (e.Message.Role != "" && e.Message.Role != "assistant") {
				invalidate()
				continue
			}
			if total == 0 {
				continue
			}
			last = &TranscriptUsage{
				ProviderSessionID:   e.SessionID,
				Model:               e.Message.Model,
				Tokens:              total,
				InputTokens:         u.InputTokens,
				CacheReadTokens:     u.CacheReadInputTokens,
				CacheCreationTokens: u.CacheCreationInputTokens,
				OutputTokens:        u.OutputTokens,
			}
		case e.Type == "event_msg" && e.Payload.Type == "token_count":
			// Codex shape: last_token_usage.input_tokens already includes
			// cached tokens; total_tokens = input + output.
			if e.Payload.Info == nil || e.Payload.Info.LastTokenUsage == nil {
				continue // Rate-limit-only token_count events carry no usage.
			}
			u := e.Payload.Info.LastTokenUsage
			total, valid := transcriptTokenTotal(u.TotalTokens, u.InputTokens, u.OutputTokens)
			if !valid || u.CachedInputTokens < 0 || u.CachedInputTokens > u.InputTokens ||
				u.CacheWriteInputTokens < 0 || e.Payload.Info.ModelContextWindow < 0 {
				invalidate()
				continue
			}
			if total == 0 {
				continue
			}
			last = &TranscriptUsage{
				Tokens:          total,
				InputTokens:     u.InputTokens - u.CachedInputTokens,
				CacheReadTokens: u.CachedInputTokens,
				OutputTokens:    u.OutputTokens,
				ContextWindow:   e.Payload.Info.ModelContextWindow,
			}
		default:
			continue
		}
		unresolvedModel = false
		if last.Model == "" {
			last.Model = lastModel
		}
		last.UpdatedAt, _ = time.Parse(time.RFC3339Nano, e.Timestamp)
	}

	if unresolvedModel {
		return nil, mayLookBack
	}
	return last, mayLookBack
}

// transcriptTokenTotal validates native counters before using them for
// context pressure. Cache counters are passed only when they are additive for
// that provider. A native total may include extra provider-accounted tokens,
// but cannot be negative or smaller than the components we already know.
func transcriptTokenTotal(reported int, components ...int) (int, bool) {
	if reported < 0 {
		return 0, false
	}
	maxInt := int(^uint(0) >> 1)
	total := 0
	for _, component := range components {
		if component < 0 || component > maxInt-total {
			return 0, false
		}
		total += component
	}
	if reported > 0 {
		if reported < total {
			return 0, false
		}
		return reported, true
	}
	return total, true
}

// ompQualifiedModel joins omp's per-message provider and model into the
// "provider/model" spelling omp's --model flag and model_change entries use.
// Claude and Codex entries carry no provider and pass through unchanged.
func ompQualifiedModel(provider, model string) string {
	if provider == "" || model == "" || strings.HasPrefix(model, provider+"/") {
		return model
	}
	return provider + "/" + model
}

// MungeProjectPath converts a working directory into the directory name
// Claude Code uses under ~/.claude/projects: every character that is not an
// ASCII letter or digit becomes '-' (e.g. /Users/x/proj -> -Users-x-proj).
func MungeProjectPath(cwd string) string {
	var b strings.Builder
	b.Grow(len(cwd))
	for _, r := range cwd {
		if (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') {
			b.WriteRune(r)
		} else {
			b.WriteByte('-')
		}
	}
	return b.String()
}

// DefaultClaudeProjectsDir returns ~/.claude/projects, or "" if the home
// directory cannot be determined.
func DefaultClaudeProjectsDir() string {
	home, err := os.UserHomeDir()
	if err != nil {
		return ""
	}
	return filepath.Join(home, ".claude", "projects")
}

// DefaultCodexSessionsDir returns ~/.codex/sessions, or "" if the home
// directory cannot be determined.
func DefaultCodexSessionsDir() string {
	home, err := os.UserHomeDir()
	if err != nil {
		return ""
	}
	return filepath.Join(home, ".codex", "sessions")
}

// FindClaudeTranscript locates the most likely transcript for a pane working
// in cwd: the most recently modified *.jsonl in the munged project directory
// whose mtime is after newerThan, falling back to the newest overall. This is
// a heuristic: multiple sessions in the same project directory cannot be told
// apart without deeper correlation.
func FindClaudeTranscript(projectsDir, cwd string, newerThan time.Time) (string, bool) {
	if projectsDir == "" || cwd == "" {
		return "", false
	}
	dir := filepath.Join(projectsDir, MungeProjectPath(cwd))
	entries, err := os.ReadDir(dir)
	if err != nil {
		return "", false
	}

	var newest, newestFresh string
	var newestT, newestFreshT time.Time
	for _, e := range entries {
		if e.IsDir() || !strings.HasSuffix(e.Name(), ".jsonl") {
			continue
		}
		fi, err := e.Info()
		if err != nil {
			continue
		}
		mt := fi.ModTime()
		if mt.After(newestT) {
			newest, newestT = filepath.Join(dir, e.Name()), mt
		}
		if mt.After(newerThan) && mt.After(newestFreshT) {
			newestFresh, newestFreshT = filepath.Join(dir, e.Name()), mt
		}
	}
	if newestFresh != "" {
		return newestFresh, true
	}
	if newest != "" {
		return newest, true
	}
	return "", false
}

// codexCwdProbeLimit bounds how many candidate rollout files are opened to
// check their session_meta cwd.
const codexCwdProbeLimit = 40

// FindCodexTranscript locates the most likely Codex rollout transcript for a
// pane working in cwd. Rollout files are grouped by date, not project, so the
// newest files (bounded probe) are opened and their session_meta cwd compared.
func FindCodexTranscript(sessionsDir, cwd string, newerThan time.Time) (string, bool) {
	if sessionsDir == "" || cwd == "" {
		return "", false
	}
	type cand struct {
		path string
		mt   time.Time
	}
	// sessions/YYYY/MM/DD/*.jsonl. The tree is date-organized, so walk the
	// date directories NEWEST-FIRST and stop once the probe budget is full —
	// a full WalkDir over every historical rollout (thousands of stats) on a
	// polled snapshot path would saturate the disk for identical answers.
	var cands []cand
	descDirs := func(dir string) []string {
		entries, err := os.ReadDir(dir)
		if err != nil {
			return nil
		}
		names := make([]string, 0, len(entries))
		for _, e := range entries {
			if e.IsDir() {
				names = append(names, e.Name())
			}
		}
		sort.Sort(sort.Reverse(sort.StringSlice(names)))
		return names
	}
collect:
	for _, year := range descDirs(sessionsDir) {
		for _, month := range descDirs(filepath.Join(sessionsDir, year)) {
			for _, day := range descDirs(filepath.Join(sessionsDir, year, month)) {
				dayDir := filepath.Join(sessionsDir, year, month, day)
				entries, err := os.ReadDir(dayDir)
				if err != nil {
					continue
				}
				dayStart := len(cands)
				for _, e := range entries {
					if e.IsDir() || !strings.HasSuffix(e.Name(), ".jsonl") {
						continue
					}
					fi, err := e.Info()
					if err != nil {
						continue
					}
					cands = append(cands, cand{path: filepath.Join(dayDir, e.Name()), mt: fi.ModTime()})
				}
				sort.Slice(cands[dayStart:], func(i, j int) bool {
					return cands[dayStart+i].mt.After(cands[dayStart+j].mt)
				})
				if len(cands) >= codexCwdProbeLimit {
					cands = cands[:codexCwdProbeLimit]
					break collect
				}
			}
		}
	}

	var fallback string
	for _, c := range cands {
		if !codexSessionMatchesCwd(c.path, cwd) {
			continue
		}
		if c.mt.After(newerThan) {
			return c.path, true // cands sorted newest-first
		}
		if fallback == "" {
			fallback = c.path
		}
	}
	if fallback != "" {
		return fallback, true
	}
	return "", false
}

// codexSessionMatchesCwd reads the head of a rollout file and reports whether
// its session_meta cwd equals cwd.
func codexSessionMatchesCwd(path, cwd string) bool {
	f, err := os.Open(path)
	if err != nil {
		return false
	}
	defer f.Close()
	// session_meta is the first line but carries large base_instructions;
	// read a bounded head and parse the first line only.
	head := make([]byte, 128*1024)
	n, _ := io.ReadFull(f, head)
	head = head[:n]
	if nl := bytes.IndexByte(head, '\n'); nl >= 0 {
		head = head[:nl]
	}
	var e transcriptEntry
	if err := json.Unmarshal(head, &e); err != nil {
		// The session_meta line can exceed the probe window (it embeds the
		// full base instructions). Fall back to substring checks for the
		// exact cwd JSON pair — still excluding subagent rollouts, which
		// share the main session's cwd but describe a different (usually
		// tiny) context.
		if bytes.Contains(head, []byte(`"thread_source":"subagent"`)) {
			return false
		}
		needle, merr := json.Marshal(cwd)
		if merr != nil {
			return false
		}
		return bytes.Contains(head, append([]byte(`"cwd":`), needle...))
	}
	if e.Type != "session_meta" {
		return false
	}
	// Subagent rollouts live in the same date tree with a matching cwd and
	// are often the newest files by mtime; attributing one to the main pane
	// reports the subagent's token count instead of the pane's.
	if e.Payload.ThreadSource == "subagent" {
		return false
	}
	return filepath.Clean(e.Payload.Cwd) == filepath.Clean(cwd)
}

// OmpStatusBarUsage converts the context gauge omp renders in its composer
// border ("6%" … "262K", or annotated "6.0%/262K") into a usage reading. It
// is the agent's own live accounting, attributed to the captured pane itself,
// so unlike transcript correlation it stays unambiguous when several omp
// panes share one working directory. Path and Model are empty; Tokens is
// derived from the percentage and window. It reports false when no gauge
// with a window is visible (for example while a selector overlay covers the
// composer).
func OmpStatusBarUsage(captured string, capturedAt time.Time) (*TranscriptUsage, bool) {
	usedPct, window, ok := agent.OmpContextUsage(captured)
	if !ok || window <= 0 {
		return nil, false
	}
	return &TranscriptUsage{
		Tokens:        int(float64(window)*usedPct/100 + 0.5),
		ContextWindow: int(window),
		UpdatedAt:     capturedAt,
	}, true
}

// OpencodeStatusBarUsage converts OpenCode's live right-sidebar context block
// ("Context" / "<N> tokens" / "<P>% used") into a usage reading. When the
// sidebar shows 0% used on a fresh session, fallbackWindow supplies the
// context window; when usedPct > 0 and tokensUsed > 0, the effective context
// window is derived directly from OpenCode's own accounting.
func OpencodeStatusBarUsage(captured string, fallbackWindow int, capturedAt time.Time) (*TranscriptUsage, bool) {
	usedPct, tokensUsed, ok := agent.OpencodeContextUsage(captured)
	if !ok {
		return nil, false
	}
	window := fallbackWindow
	if usedPct > 0 && tokensUsed > 0 {
		derived := int(float64(tokensUsed)*100/usedPct + 0.5)
		if derived > 0 {
			window = derived
		}
	}
	if window <= 0 {
		return nil, false
	}
	return &TranscriptUsage{
		Tokens:        int(tokensUsed),
		ContextWindow: window,
		UpdatedAt:     capturedAt,
	}, true
}

// PiStatusBarUsage converts the context gauge pi renders in its footer stats
// row (e.g. "12.5%/200k") into a usage reading. Like OmpStatusBarUsage, this
// is attributed to the captured pane directly and stays unambiguous when
// multiple pi panes share a working directory.
func PiStatusBarUsage(captured string, capturedAt time.Time) (*TranscriptUsage, bool) {
	usedPct, window, ok := agent.PiContextUsage(captured)
	if !ok || window <= 0 {
		return nil, false
	}
	return &TranscriptUsage{
		Tokens:        int(float64(window)*usedPct/100 + 0.5),
		ContextWindow: int(window),
		UpdatedAt:     capturedAt,
	}, true
}

// LatestAgentTranscriptUsage finds the transcript for an agent pane by agent
// type and working directory and returns its last usage record. agentType is
// NTM's normalized agent type string ("claude", "codex", ...). newerThan
// filters transcripts by mtime (zero time accepts any). Returns (nil, false)
// when no transcript is found or it has no usage records.
func LatestAgentTranscriptUsage(agentType, cwd string, newerThan time.Time) (*TranscriptUsage, bool) {
	var path string
	var ok bool
	canonical := agent.AgentType(agentType).Canonical()
	switch canonical {
	case agent.AgentTypeClaudeCode:
		path, ok = FindClaudeTranscript(DefaultClaudeProjectsDir(), cwd, newerThan)
	case agent.AgentTypeCodex:
		path, ok = FindCodexTranscript(DefaultCodexSessionsDir(), cwd, newerThan)
	case agent.AgentTypeGemini:
		home, _ := os.UserHomeDir()
		ctx, cancel := stdcontext.WithTimeout(stdcontext.Background(), 2*time.Second)
		defer cancel()
		path, ok = agentsession.FindGeminiTranscriptForCwd(ctx, home, cwd, newerThan)
	case agent.AgentTypeOmp:
		// The omp store layout is owned by agentsession (shared with
		// session capture/resume discovery).
		home, _ := os.UserHomeDir()
		path, _ = agentsession.NewestOmpTranscriptForCwd(agentsession.OmpSessionRoots(home, os.Getenv), cwd, newerThan, nil)
		ok = path != ""
	case agent.AgentTypePi:
		home, _ := os.UserHomeDir()
		path, _ = agentsession.NewestPiTranscriptForCwd(agentsession.PiSessionRoots(home, cwd, os.Getenv, ""), cwd, newerThan, nil)
		ok = path != ""
	default:
		// Other agent CLIs (cursor, ...) do not yet have known
		// transcript locations; fall back to scrollback estimation.
		return nil, false
	}
	if !ok {
		return nil, false
	}
	usage, err := ReadLatestTranscriptUsage(path)
	if err != nil || usage == nil {
		return nil, false
	}
	if canonical == agent.AgentTypeGemini && usage.ProviderSessionID == "" {
		return nil, false // A native Gemini path must contain Gemini accounting.
	}
	return usage, true
}

// ProcessTranscriptUsage reads usage from the transcript of the session the
// agent process under panePID is writing, found through the pane's process
// tree (agentsession.DiscoverProcessSession). That binding is exact per pane,
// so it holds where (agent type, cwd) correlation cannot attribute a
// transcript: several panes of one agent type sharing a directory, the normal
// NTM swarm layout. It reports false when there is no exact binding.
func ProcessTranscriptUsage(ctx stdcontext.Context, agentType string, panePID int) (*TranscriptUsage, bool) {
	return processTranscriptUsage(ctx, agentType, panePID, agentsession.DiscoverProcessSession, readBoundTranscriptUsage)
}

func processTranscriptUsage(ctx stdcontext.Context, agentType string, panePID int,
	discover func(stdcontext.Context, string, int) *agentsession.Info,
	read func(*agentsession.Info) (*TranscriptUsage, bool)) (*TranscriptUsage, bool) {
	if ctx == nil || ctx.Err() != nil || discover == nil || read == nil {
		return nil, false
	}
	info := discover(ctx, agentType, panePID)
	if ctx.Err() != nil {
		return nil, false
	}
	usage, ok := read(info)
	if !ok || usage == nil || ctx.Err() != nil {
		return nil, false
	}
	if info != nil && info.Provider == "claude" {
		// /clear, a replaced native child, or a transcript replacement can
		// occur while accounting is read. Reobserve the live process record;
		// a pathname and a still-running pane shell are insufficient.
		current := discover(ctx, agentType, panePID)
		if ctx.Err() != nil || !agentsession.SameProcessSession(info, current) {
			return nil, false
		}
	}
	return usage, ok
}

// MaxPaneContextUsage measures only the selected physical panes for optional
// prompt enrichment. A shared broadcast must respect its fullest known target.
// Unknown usage is distinct from a measured zero and never invents capacity
// from scrollback, cwd correlation, or a provider's quota percentage.
//
// All probes share a two-second budget. Exhausting this optional budget keeps
// any readings already obtained; canceling the caller discards them and fails
// the operation. stopAt allows returning as soon as the caller's skip threshold
// is reached. Percentages are truncated to the injection engines' whole-percent
// contract, so a reading just below the threshold is never rounded up.
// MaxPaneContextUsageTimeout bounds the shared optional capacity-measurement
// probe budget across selected panes. Declared as var so tests can exercise
// probe timeout behavior without sleeping the full 2s production wall.
var MaxPaneContextUsageTimeout = 2 * time.Second

func MaxPaneContextUsage(ctx stdcontext.Context, client *tmux.Client, panes []tmux.Pane, stopAt int) (percent int, known bool, err error) {
	if ctx == nil {
		return 0, false, fmt.Errorf("pane context measurement requires an operation context")
	}
	if err := ctx.Err(); err != nil {
		return 0, false, err
	}
	if client == nil {
		client = tmux.DefaultClient
	}
	budget := MaxPaneContextUsageTimeout
	if budget <= 0 {
		budget = 2 * time.Second
	}
	probeCtx, cancel := stdcontext.WithTimeout(ctx, budget)
	defer cancel()
	// The budget is NTM's own, not a verdict on tmux. A capture in flight
	// when it ends sees a cancellation, which tmux's process-wide circuit
	// breaker does not count; an expired deadline counts as a wedged server,
	// so measurements that kept running out of budget opened the breaker
	// and refused every tmux command in the process. No capture is issued
	// once the budget has ended.
	capture := func(ctx stdcontext.Context, paneID string) (string, error) {
		if err := ctx.Err(); err != nil {
			return "", err
		}
		tmuxCtx, stop := alerts.DeadlineAsCancel(ctx)
		defer stop()
		return client.CapturePaneVisibleContext(tmuxCtx, paneID)
	}
	percent, known = maxPaneContextUsage(probeCtx, panes, stopAt, client.Remote == "",
		capture, ProcessTranscriptUsage, time.Now)
	if err := ctx.Err(); err != nil {
		return 0, false, err
	}
	return percent, known, nil
}

func maxPaneContextUsage(ctx stdcontext.Context, panes []tmux.Pane, stopAt int, local bool,
	capture func(stdcontext.Context, string) (string, error),
	transcript func(stdcontext.Context, string, int) (*TranscriptUsage, bool),
	now func() time.Time,
) (percent int, known bool) {
	seen := make(map[string]bool, len(panes))
	for _, pane := range panes {
		if ctx.Err() != nil {
			break
		}
		if pane.Dead || pane.IsServicePane() || !strings.HasPrefix(pane.ID, "%") || seen[pane.ID] {
			continue
		}
		if _, err := strconv.ParseUint(strings.TrimPrefix(pane.ID, "%"), 10, 64); err != nil {
			continue // a window-local index cannot identify measurement evidence
		}
		seen[pane.ID] = true
		agentType := agent.AgentType(pane.Type).Canonical()
		switch agentType {
		case agent.AgentTypeClaudeCode, agent.AgentTypeCodex, agent.AgentTypeGemini, agent.AgentTypeAntigravity, agent.AgentTypeOmp, agent.AgentTypePi, agent.AgentTypeOpencode:
		default:
			continue
		}
		var used float64
		var measured bool
		// Only these existing parsers establish a native context gauge from
		// its live composer/footer/sidebar structure. Codex's generic percentage
		// regex can match quoted history, so Codex uses exact transcript binding.
		if agentType == agent.AgentTypeGemini || agentType == agent.AgentTypeOmp || agentType == agent.AgentTypePi || agentType == agent.AgentTypeOpencode {
			if visible, err := capture(ctx, pane.ID); err == nil && ctx.Err() == nil {
				if agentType == agent.AgentTypeOmp {
					composer := agent.ParseOmpComposer(visible)
					if composer.Found && composer.RowsBelow == 0 {
						used, _, measured = agent.OmpContextUsage(visible)
					}
				} else if agentType == agent.AgentTypePi {
					composer := agent.ParsePiComposer(visible)
					if composer.Found {
						used, _, measured = agent.PiContextUsage(visible)
					}
				} else if agentType == agent.AgentTypeOpencode {
					used, _, measured = agent.OpencodeContextUsage(visible)
				} else if parsed, err := agent.NewParser().ParseWithHint(visible, agentType); err == nil && parsed.ContextRemaining != nil {
					used, measured = 100-*parsed.ContextRemaining, true
				}
			}
		}
		if !measured && local && pane.PID > 0 && ctx.Err() == nil {
			if usage, ok := transcript(ctx, string(agentType), pane.PID); ok {
				used, measured = freshTranscriptUsagePercent(usage, now())
			}
		}
		if ctx.Err() != nil {
			break
		}
		if measured {
			percent, known = max(percent, int(used)), true
			if stopAt > 0 && percent >= stopAt {
				return percent, known
			}
		}
	}
	return percent, known
}

func freshTranscriptUsagePercent(usage *TranscriptUsage, now time.Time) (float64, bool) {
	if usage == nil || usage.WindowEstimated || usage.Tokens < 0 || usage.ContextWindow < 0 || TranscriptConfidence(usage.UpdatedAt, now) != "high" {
		return 0, false
	}
	limit := usage.ContextWindow
	if limit == 0 {
		var known bool
		limit, known = models.LookupContextLimit(usage.Model)
		if !known {
			return 0, false
		}
	}
	return min(float64(usage.Tokens)*100/float64(limit), 100), true
}

func readBoundTranscriptUsage(info *agentsession.Info) (*TranscriptUsage, bool) {
	if info == nil || info.SourcePath == "" {
		return nil, false
	}
	path := info.SourcePath
	if info.Provider == "claude" && (!agentsession.SameProcessSession(info, info) ||
		filepath.Base(path) != info.SessionID+".jsonl") {
		return nil, false
	}
	if info.Provider == "antigravity" {
		path = agentsession.AntigravityTranscriptPath(info)
		if path == "" {
			return nil, false
		}
	}
	usage, err := ReadLatestTranscriptUsage(path)
	if err != nil || usage == nil {
		return nil, false
	}
	if info.Provider == "claude" {
		// Native accounting must identify the record's exact main session.
		// A readable sibling file, a copied session ID, or a replaced path
		// cannot turn generic discovery into automatic rotation evidence.
		if usage.ProviderSessionID == "" || usage.ProviderSessionID != info.SessionID ||
			!agentsession.SameProcessSession(info, info) {
			return nil, false
		}
		return usage, true
	}
	if info.Provider == "antigravity" || antigravityLogID(path) != "" {
		if info.Provider != "antigravity" || usage.ProviderSessionID != info.SessionID {
			return nil, false
		}
		return usage, true
	}
	if info.Provider == "gemini" || usage.ProviderSessionID != "" {
		// Reopening a discovered pathname must not silently bind a replaced
		// file or another provider's transcript to this pane.
		if info.Provider != "gemini" || usage.ProviderSessionID == "" || usage.ProviderSessionID != info.SessionID {
			return nil, false
		}
	}
	return usage, true
}

// PaneTranscriptRef is one agent pane for AttributePaneTranscripts.
type PaneTranscriptRef struct {
	PaneID    string
	AgentType string // transcript agent type: "claude", "codex", "gemini", "omp"
	PID       int    // the pane's shell PID; 0 when unknown
	Cwd       string // the pane's working directory; "" when unknown
}

// AttributePaneTranscripts attributes session transcript usage to panes,
// keyed by pane ID. It is the one attribution rule every reader of pane
// transcripts shares (robot context and snapshot, the coordinator's rotation
// trigger).
//
// known holds readings already attributed to a pane by other means (omp's own
// context gauge). byProcess binds a pane through its agent process's session
// (exact per pane; may be nil). Claude requires that exact binding: even a sole
// managed pane can share its directory with an unmanaged Claude conversation.
// Other providers may use byCwd to find the newest transcript for a sole pane
// of that type in a directory. Panes resolved through known or byProcess still
// count toward their directory for that ambiguity rule.
func AttributePaneTranscripts(panes []PaneTranscriptRef, known map[string]*TranscriptUsage, byProcess func(agentType string, pid int) (*TranscriptUsage, bool), byCwd func(agentType, cwd string) (*TranscriptUsage, bool)) map[string]*TranscriptUsage {
	type group struct{ agentType, cwd string }
	groups := make(map[group][]string)
	result := make(map[string]*TranscriptUsage, len(panes))
	for paneID, usage := range known {
		if usage != nil {
			result[paneID] = usage
		}
	}
	for _, pane := range panes {
		if result[pane.PaneID] == nil && byProcess != nil && pane.PID > 0 {
			if usage, ok := byProcess(pane.AgentType, pane.PID); ok && usage != nil {
				result[pane.PaneID] = usage
			}
		}
		if pane.Cwd != "" && agent.AgentType(pane.AgentType).Canonical() != agent.AgentTypeClaudeCode {
			key := group{agentType: pane.AgentType, cwd: pane.Cwd}
			groups[key] = append(groups[key], pane.PaneID)
		}
	}
	if byCwd == nil {
		return result
	}
	for key, paneIDs := range groups {
		if len(paneIDs) != 1 || result[paneIDs[0]] != nil {
			continue // ambiguous attribution: no transcript beats a wrong one
		}
		if usage, ok := byCwd(key.agentType, key.cwd); ok && usage != nil {
			result[paneIDs[0]] = usage
		}
	}
	return result
}

// TranscriptConfidence maps transcript freshness to a confidence label:
// "high" when the transcript was updated within TranscriptFreshness of now,
// "medium" otherwise (the session may have moved on or ended).
func TranscriptConfidence(updatedAt, now time.Time) string {
	if !updatedAt.IsZero() && !updatedAt.After(now) && now.Sub(updatedAt) < TranscriptFreshness {
		return "high"
	}
	return "medium"
}
