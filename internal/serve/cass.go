// Package serve provides REST API endpoints for CASS and CM (Memory) integration.
// cass.go implements the /api/v1/cass and /api/v1/memory endpoints.
package serve

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/Dicklesworthstone/ntm/internal/cass"
	"github.com/Dicklesworthstone/ntm/internal/cm"
	"github.com/Dicklesworthstone/ntm/internal/process"
)

// CASS/Memory-specific error codes
const (
	ErrCodeCASSUnavailable   = "CASS_UNAVAILABLE"
	ErrCodeMemoryUnavailable = "MEMORY_UNAVAILABLE"
	ErrCodeDaemonNotRunning  = "DAEMON_NOT_RUNNING"
	ErrCodeDaemonRunning     = "DAEMON_ALREADY_RUNNING"
	ErrCodeSearchFailed      = "SEARCH_FAILED"
	ErrCodeContextFailed     = "CONTEXT_FAILED"
	ErrCodeOutcomeFailed     = "OUTCOME_FAILED"
	ErrCodePrivacyFailed     = "PRIVACY_FAILED"

	cassNotIndexedMessage = "cass has no index yet: run 'cass index --full' once to build it"
)

// writeCASSCallError reports a failed cass call. An installed cass that has
// never indexed is unavailable (503 CASS_UNAVAILABLE, naming the index
// command), not a server fault; any other failure keeps its 500 and code.
func writeCASSCallError(w http.ResponseWriter, err error, code, message, reqID string) {
	if errors.Is(err, cass.ErrNotInitialized) {
		writeErrorResponse(w, http.StatusServiceUnavailable, ErrCodeCASSUnavailable, cassNotIndexedMessage, nil, reqID)
		return
	}
	writeErrorResponse(w, http.StatusInternalServerError, code, message, map[string]interface{}{"error": err.Error()}, reqID)
}

// MemoryDaemonState tracks the memory daemon status
type MemoryDaemonState string

const (
	DaemonStateStopped  MemoryDaemonState = "stopped"
	DaemonStateStarting MemoryDaemonState = "starting"
	DaemonStateRunning  MemoryDaemonState = "running"
	DaemonStateStopping MemoryDaemonState = "stopping"
)

// MemoryDaemonInfo holds information about the memory daemon
type MemoryDaemonInfo struct {
	State     MemoryDaemonState `json:"state"`
	PID       int               `json:"pid,omitempty"`
	Port      int               `json:"port,omitempty"`
	StartedAt *time.Time        `json:"started_at,omitempty"`
	SessionID string            `json:"session_id,omitempty"`
}

// PrivacySettings represents cross-agent privacy settings
type PrivacySettings struct {
	Enabled       bool     `json:"enabled"`
	AllowedAgents []string `json:"allowed_agents,omitempty"`
	UpdatedAt     string   `json:"updated_at,omitempty"`
}

// MemoryRule represents a rule from the CM playbook
type MemoryRule struct {
	ID       string `json:"id"`
	Content  string `json:"content"`
	Category string `json:"category,omitempty"`
	Source   string `json:"source,omitempty"`
}

// MemoryStore provides in-memory caching for memory operations
type MemoryStore struct {
	mu         sync.RWMutex
	daemonInfo *MemoryDaemonInfo
	daemonGen  uint64
	privacy    *PrivacySettings
	lastCheck  time.Time
}

type limitedLogBuffer struct {
	mu        sync.Mutex
	buf       bytes.Buffer
	limit     int
	truncated bool
}

func cloneMemoryDaemonInfo(info *MemoryDaemonInfo) *MemoryDaemonInfo {
	if info == nil {
		return nil
	}
	cloned := *info
	if info.StartedAt != nil {
		startedAt := *info.StartedAt
		cloned.StartedAt = &startedAt
	}
	return &cloned
}

func newLimitedLogBuffer(limit int) *limitedLogBuffer {
	if limit <= 0 {
		limit = 8 * 1024
	}
	return &limitedLogBuffer{limit: limit}
}

func (b *limitedLogBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()

	originalLen := len(p)
	if b.limit <= 0 {
		return originalLen, nil
	}
	remaining := b.limit - b.buf.Len()
	if remaining <= 0 {
		b.truncated = true
		return originalLen, nil
	}
	if len(p) > remaining {
		p = p[:remaining]
		b.truncated = true
	}
	_, _ = b.buf.Write(p)
	return originalLen, nil
}

func (b *limitedLogBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()

	if !b.truncated {
		return b.buf.String()
	}
	return b.buf.String() + "\n...[truncated]"
}

// NewMemoryStore creates a new memory store
func NewMemoryStore() *MemoryStore {
	return &MemoryStore{
		daemonInfo: &MemoryDaemonInfo{State: DaemonStateStopped},
	}
}

// GetDaemonInfo returns current daemon info
func (s *MemoryStore) GetDaemonInfo() *MemoryDaemonInfo {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return cloneMemoryDaemonInfo(s.daemonInfo)
}

// TryBeginStart atomically claims DaemonStateStarting unless another start or
// stop transition is already active in memory or a live daemon is already running.
// Returns the monotonic generation token that authorizes subsequent transitions
// for this start attempt.
func (s *MemoryStore) TryBeginStart(port int, sessionID string) (*MemoryDaemonInfo, uint64, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.daemonInfo != nil {
		if s.daemonInfo.State == DaemonStateStarting || s.daemonInfo.State == DaemonStateStopping {
			return cloneMemoryDaemonInfo(s.daemonInfo), 0, false
		}
		if s.daemonInfo.State == DaemonStateRunning && s.daemonInfo.PID > 0 && process.IsAlive(s.daemonInfo.PID) {
			return cloneMemoryDaemonInfo(s.daemonInfo), 0, false
		}
	}
	s.daemonGen++
	s.daemonInfo = &MemoryDaemonInfo{
		State:     DaemonStateStarting,
		Port:      port,
		SessionID: sessionID,
	}
	return nil, s.daemonGen, true
}

// EnsureStarting initializes DaemonStateStarting if the store is currently
// stopped (for direct callers of startMemoryDaemonAsync that bypass the HTTP
// handler's TryBeginStart) and returns the active generation token.
func (s *MemoryStore) EnsureStarting(port int, sessionID string) uint64 {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.daemonInfo == nil || s.daemonInfo.State == DaemonStateStopped {
		s.daemonGen++
		s.daemonInfo = &MemoryDaemonInfo{
			State:     DaemonStateStarting,
			Port:      port,
			SessionID: sessionID,
		}
		return s.daemonGen
	}
	if s.daemonInfo.State == DaemonStateStarting && s.daemonInfo.SessionID == sessionID {
		return s.daemonGen
	}
	return 0
}

// AdoptRunningIfStarting replaces the active starting slot with an already-live
// daemon found on disk during handleMemoryDaemonStart's post-claim recheck.
func (s *MemoryStore) AdoptRunningIfStarting(gen uint64, live *MemoryDaemonInfo) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if gen == 0 || s.daemonGen != gen || s.daemonInfo == nil || s.daemonInfo.State != DaemonStateStarting {
		return false
	}
	s.daemonGen++
	s.daemonInfo = cloneMemoryDaemonInfo(live)
	return true
}

// SetStartingPID binds the spawned child PID to the active starting transition
// so exit watchers recognize early exits during startup.
func (s *MemoryStore) SetStartingPID(gen uint64, sessionID string, pid int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if gen != 0 && s.daemonGen == gen && s.daemonInfo != nil && s.daemonInfo.State == DaemonStateStarting && s.daemonInfo.SessionID == sessionID {
		s.daemonInfo.PID = pid
	}
}

// MarkRunningIfStarting promotes the matching starting transition to running.
// Returns false if the child already exited or was stopped concurrently.
func (s *MemoryStore) MarkRunningIfStarting(gen uint64, info *MemoryDaemonInfo, expectedSessionID string, expectedPID int) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if gen == 0 || s.daemonGen != gen || s.daemonInfo == nil || s.daemonInfo.State != DaemonStateStarting || s.daemonInfo.SessionID != expectedSessionID {
		return false
	}
	if expectedPID > 0 && s.daemonInfo.PID != expectedPID {
		return false
	}
	s.daemonInfo = cloneMemoryDaemonInfo(info)
	return true
}

// MarkStoppedIfMatches transitions the matching daemon record to stopped unless
// an explicit stop is already handling it or a newer generation has started.
func (s *MemoryStore) MarkStoppedIfMatches(gen uint64, sessionID string, pid int) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if gen == 0 || s.daemonGen != gen || s.daemonInfo == nil || s.daemonInfo.SessionID != sessionID {
		return false
	}
	if s.daemonInfo.State == DaemonStateStopping {
		return false
	}
	if pid > 0 {
		if s.daemonInfo.PID != pid {
			return false
		}
	} else if s.daemonInfo.PID != 0 || s.daemonInfo.State != DaemonStateStarting {
		return false
	}
	s.daemonGen++
	s.daemonInfo = &MemoryDaemonInfo{State: DaemonStateStopped}
	return true
}

// TryBeginStop atomically claims DaemonStateStopping only when the matching
// running daemon is active in memory (or when stopping an external daemon
// whose info was just synced via currentMemoryDaemonInfo). Rejects already-
// stopped states, concurrent start/stop transitions, and stale stop calls
// targeting a superseded PID/SessionID.
func (s *MemoryStore) TryBeginStop(info *MemoryDaemonInfo) (*MemoryDaemonInfo, uint64, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.daemonInfo == nil || s.daemonInfo.State == DaemonStateStopped {
		return cloneMemoryDaemonInfo(s.daemonInfo), 0, false
	}
	if s.daemonInfo.State == DaemonStateStarting || s.daemonInfo.State == DaemonStateStopping {
		return cloneMemoryDaemonInfo(s.daemonInfo), 0, false
	}
	if s.daemonInfo.State == DaemonStateRunning && info != nil {
		if (info.PID > 0 && s.daemonInfo.PID != info.PID) || (info.SessionID != "" && s.daemonInfo.SessionID != info.SessionID) {
			return cloneMemoryDaemonInfo(s.daemonInfo), 0, false
		}
	}
	s.daemonGen++
	stopping := cloneMemoryDaemonInfo(info)
	if stopping == nil {
		stopping = cloneMemoryDaemonInfo(s.daemonInfo)
	}
	stopping.State = DaemonStateStopping
	s.daemonInfo = stopping
	return nil, s.daemonGen, true
}

// RestoreRunningIfStopping reverts a failed stop back to Running only if the
// exact stopping generation is still active.
func (s *MemoryStore) RestoreRunningIfStopping(gen uint64, info *MemoryDaemonInfo) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if gen == 0 || s.daemonGen != gen || s.daemonInfo == nil || s.daemonInfo.State != DaemonStateStopping {
		return false
	}
	s.daemonGen++
	s.daemonInfo = cloneMemoryDaemonInfo(info)
	return true
}

// MarkStoppedIfStoppingGen completes an explicit stop only if its exact
// generation is still active, preventing a delayed stop handler from clobbering
// a concurrent new start.
func (s *MemoryStore) MarkStoppedIfStoppingGen(gen uint64) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if gen == 0 || s.daemonGen != gen || s.daemonInfo == nil || s.daemonInfo.State != DaemonStateStopping {
		return false
	}
	s.daemonGen++
	s.daemonInfo = &MemoryDaemonInfo{State: DaemonStateStopped}
	return true
}

// MarkStoppedIfStopping transitions a stopping daemon record to stopped once
// its process has exited, without clobbering any newer transition.
func (s *MemoryStore) MarkStoppedIfStopping(sessionID string, pid int) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.daemonInfo == nil || s.daemonInfo.State != DaemonStateStopping {
		return false
	}
	if s.daemonInfo.SessionID != sessionID || (pid > 0 && s.daemonInfo.PID != pid) {
		return false
	}
	s.daemonGen++
	s.daemonInfo = &MemoryDaemonInfo{State: DaemonStateStopped}
	return true
}

// SyncFromDiskIfIdle updates daemonInfo from disk PID files only while no
// start/stop transition is active, preventing status polls from clobbering
// TryBeginStart or breaking MarkRunningIfStarting.
func (s *MemoryStore) SyncFromDiskIfIdle(live *MemoryDaemonInfo) *MemoryDaemonInfo {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.daemonInfo != nil && (s.daemonInfo.State == DaemonStateStarting || s.daemonInfo.State == DaemonStateStopping) {
		return cloneMemoryDaemonInfo(s.daemonInfo)
	}
	s.daemonInfo = cloneMemoryDaemonInfo(live)
	return cloneMemoryDaemonInfo(s.daemonInfo)
}

var memorySessionSeq atomic.Uint64

// Global memory store
var (
	memoryStore = NewMemoryStore()
	// A long-lived daemon must not inherit a request-scoped or function-scoped
	// context, otherwise it will be killed as soon as startup returns.
	memoryDaemonCommand = func(projectDir string, port int) *exec.Cmd {
		cmd := exec.Command("cm", "serve", "--port", fmt.Sprintf("%d", port))
		cmd.Dir = projectDir
		return cmd
	}
	memoryDaemonStartupTimeout = 2 * time.Second
)

// Request/Response types

// CASSSearchRequest is the request body for POST /api/v1/cass/search
type CASSSearchRequest struct {
	Query     string `json:"query"`
	Limit     int    `json:"limit,omitempty"`
	Offset    int    `json:"offset,omitempty"`
	Agent     string `json:"agent,omitempty"`
	Workspace string `json:"workspace,omitempty"`
	Since     string `json:"since,omitempty"`
	Until     string `json:"until,omitempty"`
	Cursor    string `json:"cursor,omitempty"`
	Fields    string `json:"fields,omitempty"`
	MaxTokens int    `json:"max_tokens,omitempty"`
	Aggregate string `json:"aggregate,omitempty"`
	Explain   bool   `json:"explain,omitempty"`
	Highlight bool   `json:"highlight,omitempty"`
}

// CASSStatusResponse is the response for GET /api/v1/cass/status
type CASSStatusResponse struct {
	Installed     bool   `json:"installed"`
	Healthy       bool   `json:"healthy"`
	Version       string `json:"version,omitempty"`
	DatabaseSize  int64  `json:"database_size,omitempty"`
	DocCount      int64  `json:"doc_count,omitempty"`
	LastIndexed   string `json:"last_indexed,omitempty"`
	NeedsReindex  bool   `json:"needs_reindex,omitempty"`
	ReindexReason string `json:"reindex_reason,omitempty"`
}

// MemoryContextRequest is the request body for POST /api/v1/memory/context.
//
// Workspace, when set, becomes the CM workspace scope so same-basename
// projects do not share memory results (#132). Empty Workspace falls through
// to the unscoped query for callers that don't track workspace identity.
type MemoryContextRequest struct {
	Task        string `json:"task"`
	Workspace   string `json:"workspace,omitempty"`
	MaxRules    int    `json:"max_rules,omitempty"`
	MaxSnippets int    `json:"max_snippets,omitempty"`
}

// MemoryOutcomeRequest is the request body for POST /api/v1/memory/outcome
type MemoryOutcomeRequest struct {
	Status    string   `json:"status"` // success, failure, partial
	RuleIDs   []string `json:"rule_ids,omitempty"`
	Sentiment string   `json:"sentiment,omitempty"`
	Notes     string   `json:"notes,omitempty"`
}

// MemoryDaemonRequest is the request body for POST /api/v1/memory/daemon/start
type MemoryDaemonRequest struct {
	Port      int    `json:"port,omitempty"`
	SessionID string `json:"session_id,omitempty"`
}

// PrivacyUpdateRequest is the request body for PUT /api/v1/memory/privacy
type PrivacyUpdateRequest struct {
	Enabled bool     `json:"enabled"`
	Agents  []string `json:"agents,omitempty"`
}

// registerCASSRoutes registers all CASS and memory-related routes
func (s *Server) registerCASSRoutes(r chi.Router) {
	r.Route("/cass", func(r chi.Router) {
		// Read operations
		r.With(s.RequirePermission(PermReadMemory)).Get("/status", s.handleCASSStatus)
		r.With(s.RequirePermission(PermReadMemory)).Get("/capabilities", s.handleCASSCapabilities)
		r.With(s.RequirePermission(PermReadMemory)).Post("/search", s.handleCASSSearch)
		r.With(s.RequirePermission(PermReadMemory)).Get("/insights", s.handleCASSInsights)
		r.With(s.RequirePermission(PermReadMemory)).Get("/timeline", s.handleCASSTimeline)
		r.With(s.RequirePermission(PermReadMemory)).Get("/preview", s.handleCASSPreview)
	})

	r.Route("/memory", func(r chi.Router) {
		// Daemon management
		r.Route("/daemon", func(r chi.Router) {
			r.With(s.RequirePermission(PermReadMemory)).Get("/status", s.handleMemoryDaemonStatus)
			r.With(s.RequirePermission(PermWriteMemory)).Post("/start", s.handleMemoryDaemonStart)
			r.With(s.RequirePermission(PermWriteMemory)).Post("/stop", s.handleMemoryDaemonStop)
		})

		// Context and outcome
		r.With(s.RequirePermission(PermReadMemory)).Post("/context", s.handleMemoryContext)
		r.With(s.RequirePermission(PermWriteMemory)).Post("/outcome", s.handleMemoryOutcome)

		// Privacy settings
		r.With(s.RequirePermission(PermReadMemory)).Get("/privacy", s.handleMemoryPrivacyGet)
		r.With(s.RequirePermission(PermWriteMemory)).Put("/privacy", s.handleMemoryPrivacyUpdate)

		// Rules
		r.With(s.RequirePermission(PermReadMemory)).Get("/rules", s.handleMemoryRules)
	})
}

// CASS Handlers

// handleCASSStatus returns the current CASS status
func (s *Server) handleCASSStatus(w http.ResponseWriter, r *http.Request) {
	reqID := requestIDFromContext(r.Context())
	slog.Info("cass status request", "request_id", reqID)

	client := cass.NewClient()
	installed := client.IsInstalled()

	status := CASSStatusResponse{
		Installed: installed,
	}

	if installed {
		ctx, cancel := context.WithTimeout(r.Context(), 10*time.Second)
		defer cancel()

		// Get full status
		if version, err := client.Version(ctx); err == nil {
			status.Version = version
		}
		if statusResp, err := client.Status(ctx); err == nil {
			status.Healthy = statusResp.IsHealthy()
			status.DatabaseSize = statusResp.Database.SizeBytes
			status.DocCount = statusResp.Index.Documents
			lastIndexedAt := statusResp.Index.EffectiveLastIndexedAt(statusResp.LastIndexedAt)
			if !lastIndexedAt.IsZero() {
				status.LastIndexed = lastIndexedAt.Format(time.RFC3339)
			}
		}

		// Check if reindex needed
		needsReindex, reason := client.NeedsReindex(ctx)
		status.NeedsReindex = needsReindex
		status.ReindexReason = reason
	}

	writeSuccessResponse(w, http.StatusOK, map[string]interface{}{
		"installed":      status.Installed,
		"healthy":        status.Healthy,
		"version":        status.Version,
		"database_size":  status.DatabaseSize,
		"doc_count":      status.DocCount,
		"last_indexed":   status.LastIndexed,
		"needs_reindex":  status.NeedsReindex,
		"reindex_reason": status.ReindexReason,
	}, reqID)
}

// handleCASSCapabilities returns CASS capabilities
func (s *Server) handleCASSCapabilities(w http.ResponseWriter, r *http.Request) {
	reqID := requestIDFromContext(r.Context())

	client := cass.NewClient()
	if !client.IsInstalled() {
		writeErrorResponse(w, http.StatusServiceUnavailable, ErrCodeCASSUnavailable,
			"CASS is not installed", nil, reqID)
		return
	}

	ctx, cancel := context.WithTimeout(r.Context(), 10*time.Second)
	defer cancel()

	caps, err := client.Capabilities(ctx)
	if err != nil {
		slog.Warn("failed to get cass capabilities", "error", err, "request_id", reqID)
		writeCASSCallError(w, err, ErrCodeCASSUnavailable, "Failed to get CASS capabilities", reqID)
		return
	}

	writeSuccessResponse(w, http.StatusOK, map[string]interface{}{
		"crate_version":    caps.CrateVersion,
		"api_version":      caps.APIVersion,
		"contract_version": caps.ContractVersion,
		"features":         caps.Features,
		"connectors":       caps.Connectors,
		"limits":           caps.Limits.ToMap(),
	}, reqID)
}

// handleCASSSearch performs a search query
func (s *Server) handleCASSSearch(w http.ResponseWriter, r *http.Request) {
	reqID := requestIDFromContext(r.Context())

	client := cass.NewClient()
	if !client.IsInstalled() {
		writeErrorResponse(w, http.StatusServiceUnavailable, ErrCodeCASSUnavailable,
			"CASS is not installed", nil, reqID)
		return
	}

	var req CASSSearchRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeErrorResponse(w, http.StatusBadRequest, ErrCodeBadRequest,
			"Invalid request body", nil, reqID)
		return
	}

	if req.Query == "" {
		writeErrorResponse(w, http.StatusBadRequest, ErrCodeBadRequest,
			"Query is required", nil, reqID)
		return
	}

	slog.Info("cass search request", "request_id", reqID, "query", req.Query)

	ctx, cancel := context.WithTimeout(r.Context(), 30*time.Second)
	defer cancel()

	// Cap user-provided limits to prevent resource exhaustion
	searchLimit := req.Limit
	if searchLimit <= 0 || searchLimit > 500 {
		searchLimit = 500
	}
	searchMaxTokens := req.MaxTokens
	if searchMaxTokens > 50000 {
		searchMaxTokens = 50000
	}
	opts := cass.SearchOptions{
		Query:     req.Query,
		Limit:     searchLimit,
		Offset:    req.Offset,
		Agent:     req.Agent,
		Workspace: req.Workspace,
		Since:     req.Since,
		Until:     req.Until,
		Cursor:    req.Cursor,
		Fields:    req.Fields,
		MaxTokens: searchMaxTokens,
		Aggregate: req.Aggregate,
		Explain:   req.Explain,
		Highlight: req.Highlight,
	}

	result, err := client.Search(ctx, opts)
	if err != nil {
		slog.Warn("cass search failed", "error", err, "request_id", reqID)
		writeCASSCallError(w, err, ErrCodeSearchFailed, "Search failed", reqID)
		return
	}

	// Convert hits to maps
	hits := make([]map[string]interface{}, 0, len(result.Hits))
	for _, hit := range result.Hits {
		h := map[string]interface{}{
			"source_path": hit.SourcePath,
			"agent":       hit.Agent,
			"workspace":   hit.Workspace,
			"title":       hit.Title,
			"score":       hit.Score,
			"snippet":     hit.Snippet,
			"match_type":  hit.MatchType,
		}
		if hit.LineNumber != nil {
			h["line_number"] = *hit.LineNumber
		}
		if hit.Content != "" {
			h["content"] = hit.Content
		}
		if hit.SessionID != "" {
			h["session_id"] = hit.SessionID
		}
		if hit.CreatedAt != nil {
			h["created_at"] = hit.CreatedAt.Format(time.RFC3339)
		}
		hits = append(hits, h)
	}

	response := map[string]interface{}{
		"query":         result.Query,
		"limit":         result.Limit,
		"offset":        result.Offset,
		"count":         result.Count,
		"total_matches": result.TotalMatches,
		"hits":          hits,
		"has_more":      result.HasMore(),
	}

	if result.Meta != nil {
		response["meta"] = map[string]interface{}{
			"took_ms":           result.Meta.TookMs,
			"index_size":        result.Meta.IndexSize,
			"version":           result.Meta.Version,
			"wildcard_fallback": result.Meta.WildcardFallback,
			"next_cursor":       result.Meta.NextCursor,
		}
	}

	if result.Aggregations != nil {
		response["aggregations"] = result.Aggregations
	}

	// Publish search event
	s.publishMemoryEvent("cass.search", map[string]interface{}{
		"query":         req.Query,
		"total_matches": result.TotalMatches,
		"count":         result.Count,
	})

	writeSuccessResponse(w, http.StatusOK, response, reqID)
}

// handleCASSInsights returns aggregated insights
func (s *Server) handleCASSInsights(w http.ResponseWriter, r *http.Request) {
	reqID := requestIDFromContext(r.Context())

	client := cass.NewClient()
	if !client.IsInstalled() {
		writeErrorResponse(w, http.StatusServiceUnavailable, ErrCodeCASSUnavailable,
			"CASS is not installed", nil, reqID)
		return
	}

	ctx, cancel := context.WithTimeout(r.Context(), 30*time.Second)
	defer cancel()

	// Get aggregations for agents and workspaces
	result, err := client.Search(ctx, cass.SearchOptions{
		Query:     "*",
		Limit:     0,
		Aggregate: "agent,workspace",
	})
	if err != nil {
		slog.Warn("cass insights failed", "error", err, "request_id", reqID)
		writeSuccessResponse(w, http.StatusOK, map[string]interface{}{
			"total_documents": 0,
			"agents":          []cass.AggregationBucket{},
			"workspaces":      []cass.AggregationBucket{},
			"warnings":        []string{"cass insights unavailable; returning empty aggregates"},
		}, reqID)
		return
	}

	// cass returns each field's buckets largest first.
	agents, workspaces := []cass.AggregationBucket{}, []cass.AggregationBucket{}
	if agg := result.Aggregations; agg != nil {
		if agg.Agent != nil && agg.Agent.Buckets != nil {
			agents = agg.Agent.Buckets
		}
		if agg.Workspace != nil && agg.Workspace.Buckets != nil {
			workspaces = agg.Workspace.Buckets
		}
	}

	writeSuccessResponse(w, http.StatusOK, map[string]interface{}{
		"total_documents": result.TotalMatches,
		"agents":          agents,
		"workspaces":      workspaces,
	}, reqID)
}

// handleCASSTimeline returns a timeline of recent activity
func (s *Server) handleCASSTimeline(w http.ResponseWriter, r *http.Request) {
	reqID := requestIDFromContext(r.Context())

	client := cass.NewClient()
	if !client.IsInstalled() {
		writeErrorResponse(w, http.StatusServiceUnavailable, ErrCodeCASSUnavailable,
			"CASS is not installed", nil, reqID)
		return
	}

	// Parse query params
	limit := 20
	if l := r.URL.Query().Get("limit"); l != "" {
		if parsed, err := strconv.Atoi(l); err == nil && parsed > 0 {
			limit = parsed
		}
	}
	if limit > 100 {
		limit = 100
	}

	since := r.URL.Query().Get("since")
	if since == "" {
		since = "7d"
	}

	agent := r.URL.Query().Get("agent")
	if r.URL.Query().Get("workspace") != "" {
		writeErrorResponse(w, http.StatusBadRequest, ErrCodeBadRequest,
			"cass timeline cannot filter by workspace; filter by agent or use /cass/search", nil, reqID)
		return
	}

	ctx, cancel := context.WithTimeout(r.Context(), 30*time.Second)
	defer cancel()

	result, err := client.Timeline(ctx, since, "none", agent)
	if err != nil {
		slog.Warn("cass timeline failed", "error", err, "request_id", reqID)
		writeCASSCallError(w, err, ErrCodeCASSUnavailable, "Failed to get timeline", reqID)
		return
	}

	// Most recent sessions first, capped at limit.
	sessions := result.Sessions
	sort.SliceStable(sessions, func(i, j int) bool { return sessions[i].StartedAt > sessions[j].StartedAt })
	if len(sessions) > limit {
		sessions = sessions[:limit]
	}
	entries := make([]map[string]interface{}, 0, len(sessions))
	for _, session := range sessions {
		entries = append(entries, map[string]interface{}{
			"agent":         session.Agent,
			"title":         session.Title,
			"path":          session.SourcePath,
			"message_count": session.MessageCount,
			"timestamp":     session.StartTime().UTC().Format(time.RFC3339),
		})
	}

	writeSuccessResponse(w, http.StatusOK, map[string]interface{}{
		"entries":        entries,
		"count":          len(entries),
		"total_sessions": result.TotalSessions,
		"since":          since,
	}, reqID)
}

// handleCASSPreview returns a preview of a specific document
func (s *Server) handleCASSPreview(w http.ResponseWriter, r *http.Request) {
	reqID := requestIDFromContext(r.Context())

	client := cass.NewClient()
	if !client.IsInstalled() {
		writeErrorResponse(w, http.StatusServiceUnavailable, ErrCodeCASSUnavailable,
			"CASS is not installed", nil, reqID)
		return
	}

	// Get required params
	path := r.URL.Query().Get("path")
	if path == "" {
		writeErrorResponse(w, http.StatusBadRequest, ErrCodeBadRequest,
			"Path parameter is required", nil, reqID)
		return
	}

	ctx, cancel := context.WithTimeout(r.Context(), 10*time.Second)
	defer cancel()

	// Search for the specific document
	result, err := client.Search(ctx, cass.SearchOptions{
		Query:     fmt.Sprintf("source_path:%q", path),
		Limit:     1,
		Highlight: true,
	})
	if err != nil {
		slog.Warn("cass preview failed", "error", err, "request_id", reqID)
		writeCASSCallError(w, err, ErrCodeCASSUnavailable, "Failed to get preview", reqID)
		return
	}

	if len(result.Hits) == 0 {
		writeErrorResponse(w, http.StatusNotFound, ErrCodeNotFound,
			"Document not found", nil, reqID)
		return
	}

	hit := result.Hits[0]
	response := map[string]interface{}{
		"source_path": hit.SourcePath,
		"agent":       hit.Agent,
		"workspace":   hit.Workspace,
		"title":       hit.Title,
		"content":     hit.Content,
		"snippet":     hit.Snippet,
		"match_type":  hit.MatchType,
	}
	if hit.LineNumber != nil {
		response["line_number"] = *hit.LineNumber
	}
	if hit.CreatedAt != nil {
		response["created_at"] = hit.CreatedAt.Format(time.RFC3339)
	}

	writeSuccessResponse(w, http.StatusOK, response, reqID)
}

// Memory Handlers

// handleMemoryDaemonStatus returns the memory daemon status
func (s *Server) handleMemoryDaemonStatus(w http.ResponseWriter, r *http.Request) {
	reqID := requestIDFromContext(r.Context())

	// Check if cm is installed
	if _, err := exec.LookPath("cm"); err != nil {
		writeSuccessResponse(w, http.StatusOK, map[string]interface{}{
			"installed": false,
			"state":     DaemonStateStopped,
			"message":   "cm (CASS Memory) is not installed",
		}, reqID)
		return
	}

	daemonInfo := s.currentMemoryDaemonInfo()

	writeSuccessResponse(w, http.StatusOK, map[string]interface{}{
		"installed":  true,
		"state":      daemonInfo.State,
		"pid":        daemonInfo.PID,
		"port":       daemonInfo.Port,
		"started_at": daemonInfo.StartedAt,
		"session_id": daemonInfo.SessionID,
	}, reqID)
}

func (s *Server) currentMemoryDaemonInfo() *MemoryDaemonInfo {
	current := memoryStore.GetDaemonInfo()
	if current != nil {
		switch current.State {
		case DaemonStateStarting:
			// Report live readiness to callers if the requested daemon is already
			// observable on disk, without mutating memoryStore out of Starting
			// (startMemoryDaemonAsync owns the Starting -> Running transition).
			live := s.checkMemoryDaemonMatching(current.Port, current.SessionID)
			if live.State == DaemonStateRunning {
				return live
			}
			return current
		case DaemonStateStopping:
			if current.PID > 0 && process.IsAlive(current.PID) {
				return current
			}
			if memoryStore.MarkStoppedIfStopping(current.SessionID, current.PID) {
				return &MemoryDaemonInfo{State: DaemonStateStopped}
			}
			if latest := memoryStore.GetDaemonInfo(); latest != nil {
				return latest
			}
			return &MemoryDaemonInfo{State: DaemonStateStopped}
		}
	}

	live := s.checkMemoryDaemon()
	return memoryStore.SyncFromDiskIfIdle(live)
}

// checkMemoryDaemon checks if the memory daemon is running
func (s *Server) checkMemoryDaemon() *MemoryDaemonInfo {
	return s.checkMemoryDaemonMatching(0, "")
}

func (s *Server) checkMemoryDaemonMatching(port int, sessionID string) *MemoryDaemonInfo {
	info := &MemoryDaemonInfo{State: DaemonStateStopped}

	projectDir := s.projectDirSnapshot()
	// Look for PID files in .ntm/pids
	pidsDir := filepath.Join(projectDir, ".ntm", "pids")
	entries, err := os.ReadDir(pidsDir)
	if err != nil {
		return info
	}

	for _, entry := range entries {
		name := entry.Name()
		if strings.HasPrefix(name, "cm-") && strings.HasSuffix(name, ".pid") {
			pidPath := filepath.Join(pidsDir, name)
			pidInfo, err := cm.ReadPIDFileContained(projectDir, pidPath)
			if err != nil {
				continue
			}

			// Verify the process is actually alive
			if !process.IsAlive(pidInfo.PID) {
				// Clean up stale pid file
				_ = os.Remove(pidPath)
				continue
			}

			// Extract session ID from filename
			candidateSessionID := strings.TrimPrefix(name, "cm-")
			candidateSessionID = strings.TrimSuffix(candidateSessionID, ".pid")
			if port > 0 && pidInfo.Port != port {
				continue
			}
			if sessionID != "" && candidateSessionID != sessionID {
				continue
			}

			info.State = DaemonStateRunning
			info.PID = pidInfo.PID
			info.Port = pidInfo.Port
			info.SessionID = candidateSessionID
			info.StartedAt = &pidInfo.StartedAt
			return info
		}
	}

	return info
}

func isSafeMemorySessionID(sessionID string) bool {
	if sessionID == "" || len(sessionID) > 128 || sessionID == "." || sessionID == ".." || strings.Contains(sessionID, "..") {
		return false
	}
	for _, r := range sessionID {
		if (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r == '-' || r == '_' || r == '.' {
			continue
		}
		return false
	}
	return true
}

func isValidMemoryPrivacyAgent(agent string) bool {
	if agent == "" || len(agent) > 128 || strings.HasPrefix(agent, "-") {
		return false
	}
	for _, r := range agent {
		if (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r == '-' || r == '_' || r == '.' {
			continue
		}
		return false
	}
	return true
}

func (s *Server) writeMemoryDaemonPIDFile(sessionID string, pid, port int) error {
	if !isSafeMemorySessionID(sessionID) || pid <= 0 || port <= 0 || port > 65535 {
		return errors.New("invalid memory daemon pid file metadata")
	}
	pidsDir := filepath.Join(s.projectDirSnapshot(), ".ntm", "pids")
	if err := os.MkdirAll(pidsDir, 0o700); err != nil {
		return err
	}
	data, err := json.Marshal(cm.PIDFileInfo{
		PID:       pid,
		Port:      port,
		StartedAt: time.Now().UTC(),
	})
	if err != nil {
		return err
	}
	pidPath := filepath.Join(pidsDir, fmt.Sprintf("cm-%s.pid", sessionID))
	tmpPath := fmt.Sprintf("%s.tmp.%d", pidPath, time.Now().UnixNano())
	if err := os.WriteFile(tmpPath, data, 0o600); err != nil {
		return err
	}
	if err := os.Rename(tmpPath, pidPath); err != nil {
		_ = os.Remove(tmpPath)
		return err
	}
	return nil
}

func probeMemoryDaemonPort(port int) bool {
	if port <= 0 || port > 65535 {
		return false
	}
	conn, err := net.DialTimeout("tcp", fmt.Sprintf("127.0.0.1:%d", port), 50*time.Millisecond)
	if err != nil {
		return false
	}
	_ = conn.Close()
	return true
}

func (s *Server) waitForMemoryDaemon(ctx context.Context, port int, sessionID string, spawnedPID int, portBusyBeforeStart bool, exitCh <-chan struct{}, timeout time.Duration) *MemoryDaemonInfo {
	if ctx == nil {
		ctx = context.Background()
	}
	deadline := time.Now().Add(timeout)
	shutdownCh := s.shutdownChan()
	for {
		select {
		case <-ctx.Done():
			return &MemoryDaemonInfo{State: DaemonStateStopped}
		case <-exitCh:
			return &MemoryDaemonInfo{State: DaemonStateStopped}
		case <-shutdownCh:
			return &MemoryDaemonInfo{State: DaemonStateStopped}
		default:
		}

		info := s.checkMemoryDaemonMatching(port, sessionID)
		if info.State == DaemonStateRunning {
			return info
		}
		// Production `cm serve --port <port>` does not write `.ntm/pids/cm-<session>.pid`
		// itself (only `internal/supervisor` writes those files). When the port was
		// free before we started our child and our child is still alive while the
		// port is now accepting connections, persist its PID file so status/stop
		// work end-to-end without misattributing a pre-existing listener.
		if !portBusyBeforeStart && spawnedPID > 0 && process.IsAlive(spawnedPID) && probeMemoryDaemonPort(port) {
			select {
			case <-ctx.Done():
				return &MemoryDaemonInfo{State: DaemonStateStopped}
			case <-exitCh:
				return &MemoryDaemonInfo{State: DaemonStateStopped}
			case <-shutdownCh:
				return &MemoryDaemonInfo{State: DaemonStateStopped}
			default:
			}
			if err := s.writeMemoryDaemonPIDFile(sessionID, spawnedPID, port); err == nil {
				info = s.checkMemoryDaemonMatching(port, sessionID)
				if info.State == DaemonStateRunning {
					return info
				}
			}
		}

		remaining := time.Until(deadline)
		if timeout <= 0 || remaining <= 0 {
			return info
		}
		if remaining > 25*time.Millisecond {
			remaining = 25 * time.Millisecond
		}
		timer := time.NewTimer(remaining)
		select {
		case <-ctx.Done():
			timer.Stop()
			return &MemoryDaemonInfo{State: DaemonStateStopped}
		case <-exitCh:
			timer.Stop()
			return &MemoryDaemonInfo{State: DaemonStateStopped}
		case <-shutdownCh:
			timer.Stop()
			return &MemoryDaemonInfo{State: DaemonStateStopped}
		case <-timer.C:
		}
	}
}

// handleMemoryDaemonStart starts the memory daemon
func (s *Server) handleMemoryDaemonStart(w http.ResponseWriter, r *http.Request) {
	reqID := requestIDFromContext(r.Context())

	// Check if cm is installed
	if _, err := exec.LookPath("cm"); err != nil {
		writeErrorResponse(w, http.StatusServiceUnavailable, ErrCodeMemoryUnavailable,
			"cm (CASS Memory) is not installed", nil, reqID)
		return
	}

	// Check if daemon is already running
	daemonInfo := s.checkMemoryDaemon()
	if daemonInfo.State == DaemonStateRunning {
		writeErrorResponse(w, http.StatusConflict, ErrCodeDaemonRunning,
			"Memory daemon is already running", map[string]interface{}{
				"pid":        daemonInfo.PID,
				"port":       daemonInfo.Port,
				"session_id": daemonInfo.SessionID,
			}, reqID)
		return
	}

	var req MemoryDaemonRequest
	if err := decodeOptionalJSONBody(r, &req); err != nil {
		writeErrorResponse(w, http.StatusBadRequest, ErrCodeBadRequest,
			"Invalid request body", nil, reqID)
		return
	}

	// Validate & default port
	port := req.Port
	if port == 0 {
		port = 8200
	}
	if port < 1 || port > 65535 {
		writeErrorResponse(w, http.StatusBadRequest, ErrCodeBadRequest,
			"port must be between 1 and 65535", nil, reqID)
		return
	}

	// Validate or generate session ID (prevent path traversal into .ntm/pids)
	sessionID := strings.TrimSpace(req.SessionID)
	if sessionID == "" {
		sessionID = fmt.Sprintf("rest-%d-%d", time.Now().UnixNano(), memorySessionSeq.Add(1))
	} else if !isSafeMemorySessionID(sessionID) {
		writeErrorResponse(w, http.StatusBadRequest, ErrCodeBadRequest,
			"invalid session_id: must contain only letters, digits, '.', '-', or '_'", nil, reqID)
		return
	}

	// Atomically claim the starting transition so concurrent requests cannot
	// double-spawn the daemon.
	current, startGen, ok := memoryStore.TryBeginStart(port, sessionID)
	if !ok {
		msg := "Memory daemon is already starting"
		details := map[string]interface{}{
			"state":      current.State,
			"port":       current.Port,
			"session_id": current.SessionID,
		}
		switch current.State {
		case DaemonStateStopping:
			msg = "Memory daemon is currently stopping"
		case DaemonStateRunning:
			msg = "Memory daemon is already running"
			details["pid"] = current.PID
		}
		writeErrorResponse(w, http.StatusConflict, ErrCodeDaemonRunning, msg, details, reqID)
		return
	}

	// Re-check disk PID files after claiming the slot in case a daemon finished
	// starting between our initial read and TryBeginStart.
	if live := s.checkMemoryDaemon(); live.State == DaemonStateRunning {
		memoryStore.AdoptRunningIfStarting(startGen, live)
		writeErrorResponse(w, http.StatusConflict, ErrCodeDaemonRunning,
			"Memory daemon is already running", map[string]interface{}{
				"pid":        live.PID,
				"port":       live.Port,
				"session_id": live.SessionID,
			}, reqID)
		return
	}

	slog.Info("starting memory daemon", "request_id", reqID, "port", port, "session_id", sessionID)

	// Start daemon in background under the server's tracked observer group,
	// releasing it only after broadcasting "memory.daemon.starting" so
	// immediate status/WS consumers see "starting" strictly before any terminal
	// state while shutdown 503 rejections never publish a spurious start event.
	startingPublished := make(chan struct{})
	if s.bgObservers != nil {
		if !s.bgObservers.start(func(taskCtx context.Context) {
			select {
			case <-startingPublished:
			case <-taskCtx.Done():
				memoryStore.MarkStoppedIfMatches(startGen, sessionID, 0)
				return
			}
			s.startMemoryDaemonAsync(taskCtx, port, sessionID, startGen)
		}) {
			memoryStore.MarkStoppedIfMatches(startGen, sessionID, 0)
			writeErrorResponse(w, http.StatusServiceUnavailable, ErrCodeServiceUnavail, "server is shutting down", nil, reqID)
			return
		}
	} else {
		go func() {
			<-startingPublished
			s.startMemoryDaemonAsync(context.Background(), port, sessionID, startGen)
		}()
	}

	// Publish event
	s.publishMemoryEvent("memory.daemon.starting", map[string]interface{}{
		"port":       port,
		"session_id": sessionID,
	})
	close(startingPublished)

	writeSuccessResponse(w, http.StatusAccepted, map[string]interface{}{
		"state":      DaemonStateStarting,
		"port":       port,
		"session_id": sessionID,
		"message":    "Memory daemon is starting",
	}, reqID)
}

// startMemoryDaemonAsync starts the memory daemon in the background under the
// monotonic generation token returned by TryBeginStart (or allocates one via
// EnsureStarting when startGen == 0).
func (s *Server) startMemoryDaemonAsync(ctx context.Context, port int, sessionID string, startGen uint64) {
	if ctx == nil {
		ctx = context.Background()
	}
	if startGen == 0 {
		startGen = memoryStore.EnsureStarting(port, sessionID)
	}
	if startGen == 0 {
		slog.Warn("skipping memory daemon start; another transition is active", "port", port, "session_id", sessionID)
		return
	}
	if ctx.Err() != nil {
		memoryStore.MarkStoppedIfMatches(startGen, sessionID, 0)
		return
	}
	if shutdownCh := s.shutdownChan(); shutdownCh != nil {
		select {
		case <-shutdownCh:
			memoryStore.MarkStoppedIfMatches(startGen, sessionID, 0)
			return
		default:
		}
	}
	// The daemon must outlive this startup helper, so use a plain exec.Cmd.
	cmd := memoryDaemonCommand(s.projectDirSnapshot(), port)
	if cmd == nil {
		slog.Error("failed to build memory daemon command")
		memoryStore.MarkStoppedIfMatches(startGen, sessionID, 0)
		s.publishMemoryEvent("memory.daemon.failed", map[string]interface{}{
			"error": "memory daemon command was nil",
		})
		return
	}
	if cmd.Dir == "" {
		cmd.Dir = s.projectDirSnapshot()
	}
	if cmd.WaitDelay == 0 {
		cmd.WaitDelay = 2 * time.Second
	}

	stderr := newLimitedLogBuffer(8 * 1024)
	cmd.Stderr = stderr

	portBusyBeforeStart := probeMemoryDaemonPort(port)

	if err := cmd.Start(); err != nil {
		slog.Error("failed to start memory daemon", "error", err)
		memoryStore.MarkStoppedIfMatches(startGen, sessionID, 0)
		s.publishMemoryEvent("memory.daemon.failed", map[string]interface{}{
			"error": err.Error(),
		})
		return
	}

	spawnedPID := cmd.Process.Pid
	memoryStore.SetStartingPID(startGen, sessionID, spawnedPID)
	exitCh := make(chan struct{})
	go s.watchMemoryDaemonExit(cmd, startGen, sessionID, exitCh)

	// Wait for the exact daemon requested. A one-shot check is racy while the
	// child initializes and a broad PID-file scan can misattribute another daemon.
	daemonInfo := s.waitForMemoryDaemon(ctx, port, sessionID, spawnedPID, portBusyBeforeStart, exitCh, memoryDaemonStartupTimeout)
	if daemonInfo.State == DaemonStateRunning && memoryStore.MarkRunningIfStarting(startGen, daemonInfo, sessionID, spawnedPID) {
		s.publishMemoryEvent("memory.daemon.started", map[string]interface{}{
			"pid":        daemonInfo.PID,
			"port":       daemonInfo.Port,
			"session_id": daemonInfo.SessionID,
		})
	} else {
		slog.Warn("memory daemon may have failed to start", "port", port, "pid", spawnedPID, "stderr", stderr.String())
		// Terminate the spawned child on startup timeout so failed starts never
		// leak orphaned `cm serve` processes holding ports.
		_ = stopMemoryDaemonProcess(spawnedPID, 500*time.Millisecond)
		_ = s.removeMemoryDaemonPIDFileIfMatches(sessionID, spawnedPID)
		if memoryStore.MarkStoppedIfMatches(startGen, sessionID, spawnedPID) {
			s.publishMemoryEvent("memory.daemon.failed", map[string]interface{}{
				"error": "daemon did not start successfully",
			})
		}
	}
}

// handleMemoryDaemonStop stops the memory daemon
func (s *Server) handleMemoryDaemonStop(w http.ResponseWriter, r *http.Request) {
	reqID := requestIDFromContext(r.Context())

	// Check if daemon is running (and sync external disk PID state if idle).
	daemonInfo := s.currentMemoryDaemonInfo()
	if daemonInfo.State != DaemonStateRunning {
		if daemonInfo.State == DaemonStateStarting || daemonInfo.State == DaemonStateStopping {
			msg := "Memory daemon is already stopping"
			if daemonInfo.State == DaemonStateStarting {
				msg = "Memory daemon is currently starting"
			}
			writeErrorResponse(w, http.StatusConflict, ErrCodeDaemonRunning,
				msg, map[string]interface{}{
					"state":      daemonInfo.State,
					"port":       daemonInfo.Port,
					"session_id": daemonInfo.SessionID,
				}, reqID)
			return
		}
		writeErrorResponse(w, http.StatusConflict, ErrCodeDaemonNotRunning,
			"Memory daemon is not running", nil, reqID)
		return
	}

	// Atomically claim DaemonStateStopping so concurrent stops cannot double-stop
	// and concurrent starts cannot race past a stop in progress.
	current, stopGen, ok := memoryStore.TryBeginStop(daemonInfo)
	if !ok {
		if current == nil || current.State == DaemonStateStopped {
			writeErrorResponse(w, http.StatusConflict, ErrCodeDaemonNotRunning,
				"Memory daemon is not running", nil, reqID)
			return
		}
		msg := "Memory daemon is already stopping"
		switch current.State {
		case DaemonStateStarting:
			msg = "Memory daemon is currently starting"
		case DaemonStateRunning:
			msg = "Memory daemon instance changed; retry stop"
		}
		writeErrorResponse(w, http.StatusConflict, ErrCodeDaemonRunning,
			msg, map[string]interface{}{
				"state":      current.State,
				"port":       current.Port,
				"session_id": current.SessionID,
			}, reqID)
		return
	}

	// Re-check disk PID files after claiming DaemonStateStopping so a daemon
	// that exited just before TryBeginStop returns 409 instead of a false stop.
	if live := s.checkMemoryDaemonMatching(daemonInfo.Port, daemonInfo.SessionID); live.State != DaemonStateRunning || live.PID != daemonInfo.PID {
		memoryStore.MarkStoppedIfStoppingGen(stopGen)
		writeErrorResponse(w, http.StatusConflict, ErrCodeDaemonNotRunning,
			"Memory daemon is not running", nil, reqID)
		return
	}

	slog.Info("stopping memory daemon", "request_id", reqID, "pid", daemonInfo.PID)

	if err := stopMemoryDaemonProcess(daemonInfo.PID, 2*time.Second); err != nil {
		memoryStore.RestoreRunningIfStopping(stopGen, daemonInfo)
		writeErrorResponse(w, http.StatusInternalServerError, ErrCodeInternalError,
			fmt.Sprintf("failed to stop memory daemon: %v", err), map[string]interface{}{
				"pid":        daemonInfo.PID,
				"session_id": daemonInfo.SessionID,
			}, reqID)
		return
	}

	s.removeMemoryDaemonPIDFileIfMatches(daemonInfo.SessionID, daemonInfo.PID)

	// Transition only if our exact stopping generation is still active; a status
	// poll may have already observed process exit and allowed a newer start.
	memoryStore.MarkStoppedIfStoppingGen(stopGen)

	s.publishMemoryEvent("memory.daemon.stopped", map[string]interface{}{
		"pid":        daemonInfo.PID,
		"session_id": daemonInfo.SessionID,
	})

	writeSuccessResponse(w, http.StatusOK, map[string]interface{}{
		"state":   DaemonStateStopped,
		"message": "Memory daemon stopped",
	}, reqID)
}

func (s *Server) watchMemoryDaemonExit(cmd *exec.Cmd, startGen uint64, sessionID string, exitCh chan<- struct{}) {
	defer func() {
		if exitCh != nil {
			close(exitCh)
		}
	}()
	if cmd == nil || cmd.Process == nil {
		return
	}

	pid := cmd.Process.Pid
	err := cmd.Wait()
	pidFileRemoved := s.removeMemoryDaemonPIDFileIfMatches(sessionID, pid)

	if !memoryStore.MarkStoppedIfMatches(startGen, sessionID, pid) {
		return
	}

	if err != nil {
		slog.Warn("memory daemon exited", "pid", pid, "session_id", sessionID, "pid_file_removed", pidFileRemoved, "error", err)
		s.publishMemoryEvent("memory.daemon.failed", map[string]interface{}{
			"pid":        pid,
			"session_id": sessionID,
			"error":      err.Error(),
		})
		return
	}

	slog.Info("memory daemon exited", "pid", pid, "session_id", sessionID, "pid_file_removed", pidFileRemoved)
	s.publishMemoryEvent("memory.daemon.stopped", map[string]interface{}{
		"pid":        pid,
		"session_id": sessionID,
	})
}

func (s *Server) removeMemoryDaemonPIDFileIfMatches(sessionID string, pid int) bool {
	if !isSafeMemorySessionID(sessionID) || pid <= 0 {
		return false
	}

	projectDir := s.projectDirSnapshot()
	pidPath := filepath.Join(projectDir, ".ntm", "pids", fmt.Sprintf("cm-%s.pid", sessionID))
	pidInfo, err := cm.ReadPIDFileContained(projectDir, pidPath)
	if err != nil {
		return false
	}
	if pidInfo.PID != pid {
		return false
	}

	if err := os.Remove(pidPath); err != nil && !os.IsNotExist(err) {
		slog.Warn("failed to remove memory daemon pid file", "path", pidPath, "pid", pid, "error", err)
		return false
	}
	return true
}

func stopMemoryDaemonProcess(pid int, timeout time.Duration) error {
	if pid <= 0 || !process.IsAlive(pid) {
		return nil
	}

	proc, err := os.FindProcess(pid)
	if err != nil {
		return fmt.Errorf("find process %d: %w", pid, err)
	}

	if err := proc.Signal(os.Interrupt); err != nil && process.IsAlive(pid) {
		return fmt.Errorf("interrupt pid %d: %w", pid, err)
	}
	if waitForProcessExit(pid, timeout) {
		return nil
	}

	if err := proc.Kill(); err != nil && !errors.Is(err, os.ErrProcessDone) && process.IsAlive(pid) {
		return fmt.Errorf("kill pid %d: %w", pid, err)
	}
	if waitForProcessExit(pid, 500*time.Millisecond) {
		return nil
	}

	return fmt.Errorf("pid %d is still running after interrupt/kill", pid)
}

func waitForProcessExit(pid int, timeout time.Duration) bool {
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if !process.IsAlive(pid) {
			return true
		}
		time.Sleep(50 * time.Millisecond)
	}
	return !process.IsAlive(pid)
}

// handleMemoryContext retrieves context for a task
func (s *Server) handleMemoryContext(w http.ResponseWriter, r *http.Request) {
	reqID := requestIDFromContext(r.Context())

	var req MemoryContextRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeErrorResponse(w, http.StatusBadRequest, ErrCodeBadRequest,
			"Invalid request body", nil, reqID)
		return
	}

	if req.Task == "" {
		writeErrorResponse(w, http.StatusBadRequest, ErrCodeBadRequest,
			"Task is required", nil, reqID)
		return
	}

	slog.Info("memory context request", "request_id", reqID, "task", req.Task)

	maxRules := req.MaxRules
	if maxRules == 0 {
		maxRules = 10
	}
	maxSnippets := req.MaxSnippets
	if maxSnippets == 0 {
		maxSnippets = 5
	}

	ctx, cancel := context.WithTimeout(r.Context(), 30*time.Second)
	defer cancel()

	// Try HTTP client first (if daemon is running)
	daemonInfo := s.checkMemoryDaemon()
	if daemonInfo.State == DaemonStateRunning && daemonInfo.SessionID != "" {
		client, err := cm.NewClient(s.projectDirSnapshot(), daemonInfo.SessionID)
		if err == nil {
			result, err := client.GetContext(ctx, req.Task, req.Workspace)
			if err == nil {
				var relevant, anti []cm.Rule
				var snippets []cm.HistorySnippet
				var suggested []string
				if result != nil {
					relevant = result.RelevantBullets
					anti = result.AntiPatterns
					snippets = result.HistorySnippets
					suggested = result.SuggestedQueries
				}
				writeSuccessResponse(w, http.StatusOK, formatMemoryContextPayload(req.Task, "daemon", relevant, anti, snippets, suggested, maxRules, maxSnippets), reqID)
				return
			}
		}
	}

	// Fall back to CLI client
	cliClient := cm.NewCLIClient()
	if !cliClient.IsInstalled() {
		writeErrorResponse(w, http.StatusServiceUnavailable, ErrCodeMemoryUnavailable,
			"cm (CASS Memory) is not installed", nil, reqID)
		return
	}

	result, err := cliClient.GetContext(ctx, req.Task, req.Workspace)
	if err != nil {
		slog.Warn("memory context failed", "error", err, "request_id", reqID)
		writeErrorResponse(w, http.StatusInternalServerError, ErrCodeContextFailed,
			"Failed to get context", map[string]interface{}{"error": err.Error()}, reqID)
		return
	}

	var relevant, anti []cm.Rule
	var snippets []cm.HistorySnippet
	var suggested []string
	if result != nil {
		relevant = result.RelevantBullets
		anti = result.AntiPatterns
		snippets = result.HistorySnippets
		suggested = result.SuggestedQueries
	}
	writeSuccessResponse(w, http.StatusOK, formatMemoryContextPayload(req.Task, "cli", relevant, anti, snippets, suggested, maxRules, maxSnippets), reqID)
}

func formatMemoryContextPayload(task, source string, relevant, anti []cm.Rule, hist []cm.HistorySnippet, suggested []string, maxRules, maxSnippets int) map[string]interface{} {
	if maxRules > 0 && len(relevant) > maxRules {
		relevant = relevant[:maxRules]
	}
	rules := make([]map[string]interface{}, 0, len(relevant))
	for _, r := range relevant {
		rules = append(rules, map[string]interface{}{
			"id":       r.ID,
			"content":  r.Content,
			"category": r.Category,
		})
	}

	if maxRules > 0 && len(anti) > maxRules {
		anti = anti[:maxRules]
	}
	antiPatterns := make([]map[string]interface{}, 0, len(anti))
	for _, p := range anti {
		antiPatterns = append(antiPatterns, map[string]interface{}{
			"id":       p.ID,
			"content":  p.Content,
			"category": p.Category,
		})
	}

	if maxSnippets > 0 && len(hist) > maxSnippets {
		hist = hist[:maxSnippets]
	}
	snippets := make([]map[string]interface{}, 0, len(hist))
	for _, sn := range hist {
		snippets = append(snippets, map[string]interface{}{
			"source_path": sn.SourcePath,
			"line_number": sn.LineNumber,
			"agent":       sn.Agent,
			"workspace":   sn.Workspace,
			"title":       sn.Title,
			"snippet":     sn.Snippet,
			"score":       sn.Score,
		})
	}

	if suggested == nil {
		suggested = []string{}
	}

	return map[string]interface{}{
		"task":              task,
		"relevant_rules":    rules,
		"anti_patterns":     antiPatterns,
		"history_snippets":  snippets,
		"suggested_queries": suggested,
		"source":            source,
	}
}

func normalizeMemoryPrivacyPayload(settings map[string]interface{}) map[string]interface{} {
	if settings == nil {
		return map[string]interface{}{}
	}
	// `cm privacy status/enable/disable --json` returns a nested envelope
	// `{data: {crossAgent: {enabled, agents, consentGiven, auditLog}}}`.
	// Hoist canonical top-level keys so REST and Web Cockpit callers read real state.
	data, _ := settings["data"].(map[string]interface{})
	crossAgent, _ := data["crossAgent"].(map[string]interface{})
	if crossAgent == nil {
		crossAgent, _ = settings["crossAgent"].(map[string]interface{})
	}
	if crossAgent != nil {
		if _, exists := settings["enabled"]; !exists {
			if enabled, ok := crossAgent["enabled"].(bool); ok {
				settings["enabled"] = enabled
			}
		}
		if existing, exists := settings["agents"]; !exists || existing == nil {
			if agents, ok := crossAgent["agents"]; ok && agents != nil {
				settings["agents"] = agents
			} else {
				settings["agents"] = []string{}
			}
		}
		if _, exists := settings["consent_given"]; !exists {
			if consent, ok := crossAgent["consentGiven"].(bool); ok {
				settings["consent_given"] = consent
			}
		}
		if _, exists := settings["audit_log"]; !exists {
			if auditLog, ok := crossAgent["auditLog"].(bool); ok {
				settings["audit_log"] = auditLog
			}
		}
	}
	if existing, exists := settings["agents"]; exists && existing == nil {
		settings["agents"] = []string{}
	}
	return settings
}

// handleMemoryOutcome records task outcome feedback
func (s *Server) handleMemoryOutcome(w http.ResponseWriter, r *http.Request) {
	reqID := requestIDFromContext(r.Context())

	var req MemoryOutcomeRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeErrorResponse(w, http.StatusBadRequest, ErrCodeBadRequest,
			"Invalid request body", nil, reqID)
		return
	}

	// Validate status
	var status cm.OutcomeStatus
	switch req.Status {
	case "success":
		status = cm.OutcomeSuccess
	case "failure":
		status = cm.OutcomeFailure
	case "partial":
		status = cm.OutcomePartial
	default:
		writeErrorResponse(w, http.StatusBadRequest, ErrCodeBadRequest,
			"Invalid status: must be success, failure, or partial", nil, reqID)
		return
	}

	slog.Info("memory outcome request", "request_id", reqID, "status", req.Status)

	ctx, cancel := context.WithTimeout(r.Context(), 10*time.Second)
	defer cancel()

	// Try to find a running daemon
	daemonInfo := s.checkMemoryDaemon()
	if daemonInfo.State != DaemonStateRunning || daemonInfo.SessionID == "" {
		writeErrorResponse(w, http.StatusServiceUnavailable, ErrCodeDaemonNotRunning,
			"Memory daemon is not running", nil, reqID)
		return
	}

	client, err := cm.NewClient(s.projectDirSnapshot(), daemonInfo.SessionID)
	if err != nil {
		writeErrorResponse(w, http.StatusServiceUnavailable, ErrCodeMemoryUnavailable,
			"Failed to connect to memory daemon", map[string]interface{}{"error": err.Error()}, reqID)
		return
	}

	report := cm.OutcomeReport{
		Status:    status,
		RuleIDs:   req.RuleIDs,
		Sentiment: req.Sentiment,
		Notes:     req.Notes,
	}

	if err := client.RecordOutcome(ctx, report); err != nil {
		slog.Warn("memory outcome failed", "error", err, "request_id", reqID)
		writeErrorResponse(w, http.StatusInternalServerError, ErrCodeOutcomeFailed,
			"Failed to record outcome", map[string]interface{}{"error": err.Error()}, reqID)
		return
	}

	s.publishMemoryEvent("memory.outcome", map[string]interface{}{
		"status":   req.Status,
		"rule_ids": req.RuleIDs,
	})

	writeSuccessResponse(w, http.StatusOK, map[string]interface{}{
		"recorded": true,
		"status":   req.Status,
	}, reqID)
}

// handleMemoryPrivacyGet returns privacy settings
func (s *Server) handleMemoryPrivacyGet(w http.ResponseWriter, r *http.Request) {
	reqID := requestIDFromContext(r.Context())

	ctx, cancel := context.WithTimeout(r.Context(), 30*time.Second)
	defer cancel()

	// Run cm privacy status --json
	cmd := exec.CommandContext(ctx, "cm", "privacy", "status", "--json")
	cmd.WaitDelay = 2 * time.Second
	cmd.Dir = s.projectDirSnapshot()
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr

	if err := cmd.Run(); err != nil {
		slog.Warn("privacy status failed", "error", err, "stderr", stderr.String(), "request_id", reqID)
		writeErrorResponse(w, http.StatusInternalServerError, ErrCodePrivacyFailed,
			"Failed to get privacy settings", map[string]interface{}{"error": err.Error()}, reqID)
		return
	}

	// Parse and normalize the JSON
	var settings map[string]interface{}
	if err := json.Unmarshal(stdout.Bytes(), &settings); err != nil {
		writeErrorResponse(w, http.StatusInternalServerError, ErrCodePrivacyFailed,
			"Failed to parse privacy settings", map[string]interface{}{"error": err.Error()}, reqID)
		return
	}

	writeSuccessResponse(w, http.StatusOK, normalizeMemoryPrivacyPayload(settings), reqID)
}

// handleMemoryPrivacyUpdate updates privacy settings
func (s *Server) handleMemoryPrivacyUpdate(w http.ResponseWriter, r *http.Request) {
	reqID := requestIDFromContext(r.Context())

	var req PrivacyUpdateRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeErrorResponse(w, http.StatusBadRequest, ErrCodeBadRequest,
			"Invalid request body", nil, reqID)
		return
	}

	// Validate agent names before forwarding to `cm privacy enable` so
	// caller-supplied entries cannot inject CLI flags (leading '-').
	validatedAgents := make([]string, 0, len(req.Agents))
	if req.Enabled {
		for _, rawAgent := range req.Agents {
			agentName := strings.TrimSpace(rawAgent)
			if !isValidMemoryPrivacyAgent(agentName) {
				writeErrorResponse(w, http.StatusBadRequest, ErrCodeBadRequest,
					fmt.Sprintf("invalid agent name %q: must not begin with '-' or contain special characters", rawAgent), nil, reqID)
				return
			}
			validatedAgents = append(validatedAgents, agentName)
		}
	}

	ctx, cancel := context.WithTimeout(r.Context(), 30*time.Second)
	defer cancel()

	// Enable or disable cross-agent enrichment
	var cmd *exec.Cmd
	if req.Enabled {
		args := []string{"privacy", "enable", "--json"}
		args = append(args, validatedAgents...)
		cmd = exec.CommandContext(ctx, "cm", args...)
		cmd.WaitDelay = 2 * time.Second
	} else {
		cmd = exec.CommandContext(ctx, "cm", "privacy", "disable", "--json")
		cmd.WaitDelay = 2 * time.Second
	}

	cmd.Dir = s.projectDirSnapshot()
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr

	if err := cmd.Run(); err != nil {
		slog.Warn("privacy update failed", "error", err, "stderr", stderr.String(), "request_id", reqID)
		writeErrorResponse(w, http.StatusInternalServerError, ErrCodePrivacyFailed,
			"Failed to update privacy settings", map[string]interface{}{"error": err.Error()}, reqID)
		return
	}

	s.publishMemoryEvent("memory.privacy.updated", map[string]interface{}{
		"enabled": req.Enabled,
		"agents":  req.Agents,
	})

	// Parse and return updated settings
	var settings map[string]interface{}
	if err := json.Unmarshal(stdout.Bytes(), &settings); err != nil {
		// Return success even if parsing fails
		writeSuccessResponse(w, http.StatusOK, map[string]interface{}{
			"enabled": req.Enabled,
			"agents":  req.Agents,
			"updated": true,
		}, reqID)
		return
	}

	writeSuccessResponse(w, http.StatusOK, normalizeMemoryPrivacyPayload(settings), reqID)
}

// handleMemoryRules returns available memory rules
func (s *Server) handleMemoryRules(w http.ResponseWriter, r *http.Request) {
	reqID := requestIDFromContext(r.Context())

	ctx, cancel := context.WithTimeout(r.Context(), 10*time.Second)
	defer cancel()

	// Get rules via cm context with a generic task
	cliClient := cm.NewCLIClient()
	if !cliClient.IsInstalled() {
		writeErrorResponse(w, http.StatusServiceUnavailable, ErrCodeMemoryUnavailable,
			"cm (CASS Memory) is not installed", nil, reqID)
		return
	}

	// "list all available rules" is a global discovery surface, not a
	// workspace-scoped query — leave workspace empty so CM returns the full
	// rule catalog (matches prior behavior).
	result, err := cliClient.GetContext(ctx, "list all available rules", "")
	if err != nil {
		slog.Warn("memory rules failed", "error", err, "request_id", reqID)
		writeErrorResponse(w, http.StatusInternalServerError, ErrCodeContextFailed,
			"Failed to get rules", map[string]interface{}{"error": err.Error()}, reqID)
		return
	}

	if result == nil {
		writeSuccessResponse(w, http.StatusOK, map[string]interface{}{
			"rules":         []interface{}{},
			"anti_patterns": []interface{}{},
		}, reqID)
		return
	}

	rules := make([]map[string]interface{}, 0, len(result.RelevantBullets))
	for _, r := range result.RelevantBullets {
		rules = append(rules, map[string]interface{}{
			"id":       r.ID,
			"content":  r.Content,
			"category": r.Category,
		})
	}

	antiPatterns := make([]map[string]interface{}, 0, len(result.AntiPatterns))
	for _, p := range result.AntiPatterns {
		antiPatterns = append(antiPatterns, map[string]interface{}{
			"id":       p.ID,
			"content":  p.Content,
			"category": p.Category,
		})
	}

	writeSuccessResponse(w, http.StatusOK, map[string]interface{}{
		"rules":         rules,
		"anti_patterns": antiPatterns,
	}, reqID)
}

// publishMemoryEvent publishes a memory-related WebSocket event
func (s *Server) publishMemoryEvent(eventType string, payload map[string]interface{}) {
	if s.wsHub == nil {
		return
	}
	s.wsHub.Publish("memory", eventType, payload)
}
