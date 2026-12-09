// Package serve provides REST API handlers for safety and policy management.
package serve

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"

	approvalpkg "github.com/Dicklesworthstone/ntm/internal/approval"
	"github.com/Dicklesworthstone/ntm/internal/policy"
	"github.com/Dicklesworthstone/ntm/internal/robot"
	"github.com/Dicklesworthstone/ntm/internal/state"
	"github.com/Dicklesworthstone/ntm/internal/util"
)

const maxSafetyPolicyFileBytes = 1 << 20 // 1 MiB cap for YAML policy reads

func readBoundedPolicyFile(policyPath string) ([]byte, error) {
	// Stat before opening so a FIFO/device at policyPath cannot block os.Open.
	preInfo, err := os.Stat(policyPath)
	if err != nil {
		return nil, err
	}
	if !preInfo.Mode().IsRegular() {
		return nil, fmt.Errorf("policy path is not a regular file")
	}
	if preInfo.Size() > maxSafetyPolicyFileBytes {
		return nil, fmt.Errorf("policy file exceeds %d-byte limit", maxSafetyPolicyFileBytes)
	}
	f, err := os.Open(policyPath)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() {
		return nil, fmt.Errorf("policy path is not a regular file")
	}
	data, err := io.ReadAll(io.LimitReader(f, maxSafetyPolicyFileBytes+1))
	if err != nil {
		return nil, err
	}
	if len(data) > maxSafetyPolicyFileBytes {
		return nil, fmt.Errorf("policy file exceeds %d-byte limit", maxSafetyPolicyFileBytes)
	}
	return data, nil
}

func rejectSafetySymlinkTarget(path string) error {
	info, err := os.Lstat(path)
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		return err
	}
	if info.Mode()&os.ModeSymlink != 0 {
		return fmt.Errorf("refusing to write through symlink %s", path)
	}
	return nil
}

// registerSafetyRoutes registers all safety and policy related routes.
func (s *Server) registerSafetyRoutes(r chi.Router) {
	// Safety API - destructive command protection
	r.Route("/safety", func(r chi.Router) {
		r.With(s.RequirePermission(PermReadHealth)).Get("/status", s.handleSafetyStatusV1)
		r.With(s.RequirePermission(PermReadHealth)).Get("/blocked", s.handleSafetyBlockedV1)
		r.With(s.RequirePermission(PermReadHealth)).Post("/check", s.handleSafetyCheckV1)
		r.With(s.RequirePermission(PermDangerousOps)).Post("/install", s.handleSafetyInstallV1)
		r.With(s.RequirePermission(PermDangerousOps)).Post("/uninstall", s.handleSafetyUninstallV1)
	})

	// Policy API - policy management
	r.Route("/policy", func(r chi.Router) {
		r.With(s.RequirePermission(PermReadHealth)).Get("/", s.handlePolicyGetV1)
		r.With(s.RequirePermission(PermSystemConfig)).Put("/", s.handlePolicyUpdateV1)
		r.With(s.RequirePermission(PermReadHealth)).Post("/validate", s.handlePolicyValidateV1)
		r.With(s.RequirePermission(PermSystemConfig)).Post("/reset", s.handlePolicyResetV1)
		r.With(s.RequirePermission(PermReadHealth)).Get("/automation", s.handlePolicyAutomationGetV1)
		r.With(s.RequirePermission(PermSystemConfig)).Put("/automation", s.handlePolicyAutomationUpdateV1)
		r.With(s.RequirePermission(PermSystemConfig)).Get("/decisions", s.handlePolicyDecisionsV1)
	})

	// Approvals API - dangerous action gating
	r.Route("/approvals", func(r chi.Router) {
		r.With(s.RequirePermission(PermReadApprovals)).Get("/", s.handleApprovalsListV1)
		r.With(s.RequirePermission(PermReadApprovals)).Get("/history", s.handleApprovalsHistoryV1)
		r.With(s.RequirePermission(PermReadApprovals)).Get("/{id}", s.handleApprovalGetV1)
		r.With(s.RequirePermission(PermApproveRequests)).Post("/{id}/approve", s.handleApprovalApproveV1)
		r.With(s.RequirePermission(PermApproveRequests)).Post("/{id}/deny", s.handleApprovalDenyV1)
		r.With(s.RequirePermission(PermWriteSessions)).Post("/request", s.handleApprovalRequestV1)
	})
}

// SafetyStatusResponse is the REST response for safety status.
type SafetyStatusResponse struct {
	Installed           bool   `json:"installed"`
	PolicyPath          string `json:"policy_path,omitempty"`
	BlockedCount        int    `json:"blocked_rules"`
	ApprovalCount       int    `json:"approval_rules"`
	AllowedCount        int    `json:"allowed_rules"`
	WrapperPath         string `json:"wrapper_path,omitempty"`
	GitWrapperInstalled bool   `json:"git_wrapper_installed"`
	RmWrapperInstalled  bool   `json:"rm_wrapper_installed"`
	// HookInstalled is true only when the hook script exists and Claude
	// Code's settings register it; Claude never runs unregistered scripts.
	HookInstalled     bool   `json:"hook_installed"`
	HookScriptPresent bool   `json:"hook_script_present"`
	HookRegistered    bool   `json:"hook_registered"`
	HookSettingsPath  string `json:"hook_settings_path,omitempty"`
	HookSettingsError string `json:"hook_settings_error,omitempty"`
}

var errSafetyFileExists = errors.New("safety file already exists")

func (s *Server) resolvePolicyPath() (string, bool, error) {
	if s.policyPath != "" {
		if _, err := os.Stat(s.policyPath); err == nil {
			return s.policyPath, true, nil
		} else if errors.Is(err, os.ErrNotExist) {
			return s.policyPath, false, nil
		} else {
			return "", false, fmt.Errorf("inspect policy path: %w", err)
		}
	}
	return policy.ResolveEffectivePathForProject(s.projectDirSnapshot())
}

func (s *Server) loadPolicy() (*policy.Policy, error) {
	if s.policyPath != "" {
		p, _, _, err := s.loadResolvedPolicy()
		return p, err
	}
	if projectDir := s.projectDirSnapshot(); projectDir != "" {
		return policy.LoadForProject(projectDir)
	}
	return policy.LoadOrDefault()
}

// loadResolvedPolicy snapshots projectDir once, resolves the effective policy
// path once, and loads that exact file (or DefaultPolicy when absent) so status
// and GET /policy cannot observe split-brain metadata vs rules under concurrent
// PATCH /config updates.
func (s *Server) loadResolvedPolicy() (*policy.Policy, string, bool, error) {
	policyPath, policyExists, err := s.resolvePolicyPath()
	if err != nil {
		return nil, "", false, err
	}
	if !policyExists {
		return policy.DefaultPolicy(), policyPath, false, nil
	}
	p, err := policy.Load(policyPath)
	if err != nil {
		return nil, policyPath, true, err
	}
	return p, policyPath, true, nil
}

func (s *Server) handleSafetyStatusV1(w http.ResponseWriter, r *http.Request) {
	reqID := requestIDFromContext(r.Context())

	home, err := os.UserHomeDir()
	if err != nil {
		writeErrorResponse(w, http.StatusInternalServerError, ErrCodeInternalError,
			"failed to get home directory", nil, reqID)
		return
	}

	ntmDir := filepath.Join(home, ".ntm")
	wrapperDir := filepath.Join(ntmDir, "bin")

	// Check if wrappers are installed
	gitWrapper := filepath.Join(wrapperDir, "git")
	rmWrapper := filepath.Join(wrapperDir, "rm")
	gitWrapperInstalled := safetyFileExists(gitWrapper)
	rmWrapperInstalled := safetyFileExists(rmWrapper)

	hookPath := policy.ClaudeHookScriptPath(home)
	settingsPath := policy.ClaudeUserSettingsPath(home)
	hookScriptPresent := safetyFileExists(hookPath)
	hookRegistered, registeredErr := policy.ClaudeHookRegistered(settingsPath, hookPath)
	hookInstalled := hookScriptPresent && hookRegistered

	// Load policy and path from a single projectDir snapshot.
	p, effectivePath, policyExists, err := s.loadResolvedPolicy()
	if err != nil {
		// Safety status must not present a parse or read failure as an empty
		// policy. Zero rule counts would tell an operator that no commands are
		// protected when the enforced policy is actually unavailable.
		writeErrorResponse(w, http.StatusInternalServerError, ErrCodeInternalError,
			"failed to load safety policy", nil, reqID)
		return
	}
	blocked, approval, allowed := p.Stats()
	policyPath := ""
	if policyExists {
		policyPath = effectivePath
	}

	resp := SafetyStatusResponse{
		Installed:           gitWrapperInstalled && rmWrapperInstalled && hookInstalled,
		PolicyPath:          policyPath,
		BlockedCount:        blocked,
		ApprovalCount:       approval,
		AllowedCount:        allowed,
		WrapperPath:         wrapperDir,
		GitWrapperInstalled: gitWrapperInstalled,
		RmWrapperInstalled:  rmWrapperInstalled,
		HookInstalled:       hookInstalled,
		HookScriptPresent:   hookScriptPresent,
		HookRegistered:      hookRegistered,
		HookSettingsPath:    settingsPath,
	}
	if registeredErr != nil {
		resp.HookSettingsError = registeredErr.Error()
	}

	data, err := toJSONMap(resp)
	if err != nil {
		writeErrorResponse(w, http.StatusInternalServerError, ErrCodeInternalError,
			"failed to serialize response", nil, reqID)
		return
	}

	writeSuccessResponse(w, http.StatusOK, data, reqID)
}

// SafetyBlockedResponse is the REST response for blocked commands.
type SafetyBlockedResponse struct {
	Entries []policy.BlockedEntry `json:"entries"`
	Count   int                   `json:"count"`
}

func (s *Server) handleSafetyBlockedV1(w http.ResponseWriter, r *http.Request) {
	reqID := requestIDFromContext(r.Context())

	// Parse query params
	hours := 24
	limit := 100

	if h := r.URL.Query().Get("hours"); h != "" {
		if v, err := strconv.Atoi(h); err == nil && v > 0 {
			hours = v
			if hours > 720 { // Cap at 30 days
				hours = 720
			}
		}
	}
	if l := r.URL.Query().Get("limit"); l != "" {
		if v, err := strconv.Atoi(l); err == nil && v > 0 {
			limit = v
			if limit > 10000 {
				limit = 10000
			}
		}
	}

	entries, err := policy.RecentBlocked("", hours)
	if err != nil {
		writeErrorResponse(w, http.StatusInternalServerError, ErrCodeInternalError,
			"failed to read blocked log", nil, reqID)
		return
	}

	if entries == nil {
		entries = []policy.BlockedEntry{}
	}

	// Limit entries
	if len(entries) > limit {
		entries = entries[len(entries)-limit:]
	}

	resp := SafetyBlockedResponse{
		Entries: entries,
		Count:   len(entries),
	}

	data, err := toJSONMap(resp)
	if err != nil {
		writeErrorResponse(w, http.StatusInternalServerError, ErrCodeInternalError,
			"failed to serialize response", nil, reqID)
		return
	}

	writeSuccessResponse(w, http.StatusOK, data, reqID)
}

// SafetyCheckRequest is the request to check a command against policy.
type SafetyCheckRequest struct {
	Command string `json:"command"`
}

// SafetyCheckResponse is the REST response for safety check.
type SafetyCheckResponse struct {
	Command string `json:"command"`
	Action  string `json:"action"` // allow, block, approve
	Pattern string `json:"pattern,omitempty"`
	Reason  string `json:"reason,omitempty"`
	SLB     bool   `json:"slb,omitempty"` // Requires SLB two-person approval
}

func (s *Server) handleSafetyCheckV1(w http.ResponseWriter, r *http.Request) {
	reqID := requestIDFromContext(r.Context())

	var req SafetyCheckRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeErrorResponse(w, http.StatusBadRequest, ErrCodeBadRequest,
			"invalid request body", nil, reqID)
		return
	}

	if req.Command == "" {
		writeErrorResponse(w, http.StatusBadRequest, ErrCodeBadRequest,
			"command is required", nil, reqID)
		return
	}

	p, err := s.loadPolicy()
	if err != nil {
		writeErrorResponse(w, http.StatusInternalServerError, ErrCodeInternalError,
			"failed to load policy", nil, reqID)
		return
	}

	match := p.Check(req.Command)

	resp := SafetyCheckResponse{
		Command: req.Command,
		Action:  "allow",
	}

	if match != nil {
		resp.Action = string(match.Action)
		resp.Pattern = match.Pattern
		resp.Reason = match.Reason
		resp.SLB = match.SLB
	}

	data, err := toJSONMap(resp)
	if err != nil {
		writeErrorResponse(w, http.StatusInternalServerError, ErrCodeInternalError,
			"failed to serialize response", nil, reqID)
		return
	}

	writeSuccessResponse(w, http.StatusOK, data, reqID)
}

// SafetyInstallRequest configures safety installation options.
type SafetyInstallRequest struct {
	Force bool `json:"force"`
}

// SafetyInstallResponse is the REST response for safety install.
type SafetyInstallResponse struct {
	GitWrapper string `json:"git_wrapper"`
	RmWrapper  string `json:"rm_wrapper"`
	Hook       string `json:"hook"`
	Settings   string `json:"settings"`
	Policy     string `json:"policy"`
}

func (s *Server) handleSafetyInstallV1(w http.ResponseWriter, r *http.Request) {
	reqID := requestIDFromContext(r.Context())

	var req SafetyInstallRequest
	if err := decodeOptionalJSONBody(r, &req); err != nil {
		writeErrorResponse(w, http.StatusBadRequest, ErrCodeBadRequest,
			"invalid request body", nil, reqID)
		return
	}

	home, err := os.UserHomeDir()
	if err != nil {
		writeErrorResponse(w, http.StatusInternalServerError, ErrCodeInternalError,
			"failed to get home directory", nil, reqID)
		return
	}

	ntmDir := filepath.Join(home, ".ntm")
	binDir := filepath.Join(ntmDir, "bin")
	logsDir := filepath.Join(ntmDir, "logs")

	// Resolve and validate the effective policy path BEFORE mutating wrappers
	// or Claude settings so an invalid project directory never leaves a partial
	// installation on disk.
	policyPath, policyExists, pathErr := s.resolvePolicyPath()
	if pathErr != nil {
		writeErrorResponse(w, http.StatusInternalServerError, ErrCodeInternalError,
			fmt.Sprintf("failed to resolve policy path: %v", pathErr), nil, reqID)
		return
	}
	if policyPath == "" {
		policyPath = filepath.Join(ntmDir, "policy.yaml")
		policyExists = safetyFileExists(policyPath)
	}

	gitWrapper := filepath.Join(binDir, "git")
	rmWrapper := filepath.Join(binDir, "rm")
	hookPath := policy.ClaudeHookScriptPath(home)

	// When force is false, pre-check all target wrapper/hook paths before
	// mutating disk so a conflict on rm or hook never leaves a partial install.
	if !req.Force {
		for _, target := range []string{gitWrapper, rmWrapper, hookPath} {
			if safetyFileExists(target) {
				writeErrorResponse(w, http.StatusConflict, ErrCodeConflict,
					fmt.Sprintf("%s already exists (use force=true to overwrite)", target), nil, reqID)
				return
			}
		}
	}

	// Create directories
	for _, dir := range []string{ntmDir, binDir, logsDir} {
		if err := os.MkdirAll(dir, 0755); err != nil {
			writeErrorResponse(w, http.StatusInternalServerError, ErrCodeInternalError,
				fmt.Sprintf("failed to create directory %s", dir), nil, reqID)
			return
		}
	}

	writeInstallError := func(installErr error) {
		if errors.Is(installErr, errSafetyFileExists) {
			writeErrorResponse(w, http.StatusConflict, ErrCodeConflict, installErr.Error(), nil, reqID)
			return
		}
		writeErrorResponse(w, http.StatusInternalServerError, ErrCodeInternalError, installErr.Error(), nil, reqID)
	}

	// Install git wrapper
	if err := installWrapperFile(gitWrapper, policy.GitWrapperScript, req.Force); err != nil {
		writeInstallError(err)
		return
	}

	// Install rm wrapper
	if err := installWrapperFile(rmWrapper, policy.RmWrapperScript, req.Force); err != nil {
		writeInstallError(err)
		return
	}

	// Install the Claude Code hook script and register it in Claude's
	// settings: Claude Code runs only hooks a settings file lists.
	if err := os.MkdirAll(filepath.Dir(hookPath), 0755); err != nil {
		writeErrorResponse(w, http.StatusInternalServerError, ErrCodeInternalError,
			"failed to create hook directory", nil, reqID)
		return
	}
	if err := installWrapperFile(hookPath, policy.ClaudeHookScript, req.Force); err != nil {
		writeInstallError(err)
		return
	}
	settingsPath := policy.ClaudeUserSettingsPath(home)
	if _, err := policy.RegisterClaudeHook(settingsPath, hookPath); err != nil {
		writeErrorResponse(w, http.StatusInternalServerError, ErrCodeInternalError,
			fmt.Sprintf("failed to register Claude Code hook: %v", err), nil, reqID)
		return
	}

	if !policyExists || req.Force {
		if err := os.MkdirAll(filepath.Dir(policyPath), 0o755); err != nil {
			writeErrorResponse(w, http.StatusInternalServerError, ErrCodeInternalError,
				"failed to create policy directory", nil, reqID)
			return
		}
		if err := writeDefaultPolicyFile(policyPath); err != nil {
			writeErrorResponse(w, http.StatusInternalServerError, ErrCodeInternalError,
				"failed to write policy file", nil, reqID)
			return
		}
	}

	resp := SafetyInstallResponse{
		GitWrapper: gitWrapper,
		RmWrapper:  rmWrapper,
		Hook:       hookPath,
		Settings:   settingsPath,
		Policy:     policyPath,
	}

	data, err := toJSONMap(resp)
	if err != nil {
		writeErrorResponse(w, http.StatusInternalServerError, ErrCodeInternalError,
			"failed to serialize response", nil, reqID)
		return
	}

	writeSuccessResponse(w, http.StatusOK, data, reqID)
}

// SafetyUninstallResponse is the REST response for safety uninstall.
type SafetyUninstallResponse struct {
	Removed []string `json:"removed"`
}

func (s *Server) handleSafetyUninstallV1(w http.ResponseWriter, r *http.Request) {
	reqID := requestIDFromContext(r.Context())

	home, err := os.UserHomeDir()
	if err != nil {
		writeErrorResponse(w, http.StatusInternalServerError, ErrCodeInternalError,
			"failed to get home directory", nil, reqID)
		return
	}

	removed := make([]string, 0)

	// Remove wrappers
	binDir := filepath.Join(home, ".ntm", "bin")
	for _, name := range []string{"git", "rm"} {
		path := filepath.Join(binDir, name)
		if safetyFileExists(path) {
			if err := os.Remove(path); err != nil {
				writeErrorResponse(w, http.StatusInternalServerError, ErrCodeInternalError,
					fmt.Sprintf("failed to remove %s", path), nil, reqID)
				return
			}
			removed = append(removed, path)
		}
	}

	// Unregister the hook before removing its script, so Claude Code is never
	// left pointing at a missing file.
	hookPath := policy.ClaudeHookScriptPath(home)
	settingsPath := policy.ClaudeUserSettingsPath(home)
	if changed, err := policy.UnregisterClaudeHook(settingsPath, hookPath); err != nil {
		writeErrorResponse(w, http.StatusInternalServerError, ErrCodeInternalError,
			fmt.Sprintf("failed to unregister Claude Code hook: %v", err), nil, reqID)
		return
	} else if changed {
		removed = append(removed, settingsPath+" (hooks.PreToolUse entry)")
	}
	if safetyFileExists(hookPath) {
		if err := os.Remove(hookPath); err != nil {
			writeErrorResponse(w, http.StatusInternalServerError, ErrCodeInternalError,
				"failed to remove hook", nil, reqID)
			return
		}
		removed = append(removed, hookPath)
	}

	resp := SafetyUninstallResponse{
		Removed: removed,
	}

	data, err := toJSONMap(resp)
	if err != nil {
		writeErrorResponse(w, http.StatusInternalServerError, ErrCodeInternalError,
			"failed to serialize response", nil, reqID)
		return
	}

	writeSuccessResponse(w, http.StatusOK, data, reqID)
}

// PolicyGetResponse is the REST response for policy get.
type PolicyGetResponse struct {
	Version    int                     `json:"version"`
	PolicyPath string                  `json:"policy_path,omitempty"`
	Content    string                  `json:"content,omitempty"`
	IsDefault  bool                    `json:"is_default"`
	Stats      PolicyStatsResponse     `json:"stats"`
	Automation policy.AutomationConfig `json:"automation"`
	Rules      *PolicyRulesResponse    `json:"rules,omitempty"`
}

// PolicyStatsResponse contains rule counts.
type PolicyStatsResponse struct {
	Blocked  int `json:"blocked"`
	Approval int `json:"approval"`
	Allowed  int `json:"allowed"`
	SLBRules int `json:"slb_rules"`
}

// PolicyRulesResponse contains detailed rule information.
type PolicyRulesResponse struct {
	Blocked          []PolicyRuleSummary `json:"blocked,omitempty"`
	ApprovalRequired []PolicyRuleSummary `json:"approval_required,omitempty"`
	Allowed          []PolicyRuleSummary `json:"allowed,omitempty"`
}

// PolicyRuleSummary is a simplified rule representation.
type PolicyRuleSummary struct {
	Pattern string `json:"pattern"`
	Reason  string `json:"reason,omitempty"`
	SLB     bool   `json:"slb,omitempty"`
}

func (s *Server) handlePolicyGetV1(w http.ResponseWriter, r *http.Request) {
	reqID := requestIDFromContext(r.Context())

	// Check if full rules are requested
	includeRules := r.URL.Query().Get("rules") == "true"
	includeContent := r.URL.Query().Get("content") == "true"

	// Snapshot projectDir, resolve effective policy path, and load rules once
	// so is_default, policy_path, content, and stats describe the exact same file.
	p, policyPath, policyExists, err := s.loadResolvedPolicy()
	if err != nil {
		writeErrorResponse(w, http.StatusInternalServerError, ErrCodeInternalError,
			"failed to load policy", nil, reqID)
		return
	}

	isDefault := !policyExists
	blocked, approval, allowed := p.Stats()

	// Count SLB rules
	slbCount := 0
	for _, r := range p.ApprovalRequired {
		if r.SLB {
			slbCount++
		}
	}

	resp := PolicyGetResponse{
		Version:    p.Version,
		IsDefault:  isDefault,
		Automation: p.Automation,
		Stats: PolicyStatsResponse{
			Blocked:  blocked,
			Approval: approval,
			Allowed:  allowed,
			SLBRules: slbCount,
		},
	}

	if !isDefault {
		resp.PolicyPath = policyPath
	}

	if includeRules {
		resp.Rules = &PolicyRulesResponse{
			Blocked:          toPolicyRuleSummaries(p.Blocked),
			ApprovalRequired: toPolicyRuleSummaries(p.ApprovalRequired),
			Allowed:          toPolicyRuleSummaries(p.Allowed),
		}
	}

	if includeContent {
		if isDefault {
			resp.Content = generatePolicyYAMLFromPolicy(p)
		} else {
			content, err := readBoundedPolicyFile(policyPath)
			if err != nil {
				writeErrorResponse(w, http.StatusInternalServerError, ErrCodeInternalError,
					"failed to read policy file", nil, reqID)
				return
			}
			resp.Content = string(content)
		}
	}

	data, err := toJSONMap(resp)
	if err != nil {
		writeErrorResponse(w, http.StatusInternalServerError, ErrCodeInternalError,
			"failed to serialize response", nil, reqID)
		return
	}

	writeSuccessResponse(w, http.StatusOK, data, reqID)
}

func toPolicyRuleSummaries(rules []policy.Rule) []PolicyRuleSummary {
	result := make([]PolicyRuleSummary, len(rules))
	for i, r := range rules {
		result[i] = PolicyRuleSummary{
			Pattern: r.Pattern,
			Reason:  r.Reason,
			SLB:     r.SLB,
		}
	}
	return result
}

// PolicyUpdateRequest is the request to update the policy.
type PolicyUpdateRequest struct {
	Content string `json:"content"` // YAML content
}

func (s *Server) policyYAMLDiagnostic(r *http.Request, err error) string {
	if enforcesRequestRedaction(s.requestRedactionConfig(r)) {
		// Decoder errors can quote a decoded scalar or a truncated secret that
		// output detection cannot recognize. No typed value exists to inspect.
		return "invalid YAML: check policy syntax, field names, and value types"
	}
	return fmt.Sprintf("invalid YAML: %v", err)
}

// PolicyUpdateResponse is the REST response for policy update.
type PolicyUpdateResponse struct {
	PolicyPath string              `json:"policy_path"`
	Stats      PolicyStatsResponse `json:"stats"`
}

func (s *Server) handlePolicyUpdateV1(w http.ResponseWriter, r *http.Request) {
	reqID := requestIDFromContext(r.Context())

	var req PolicyUpdateRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeErrorResponse(w, http.StatusBadRequest, ErrCodeBadRequest,
			"invalid request body", nil, reqID)
		return
	}

	if req.Content == "" {
		writeErrorResponse(w, http.StatusBadRequest, ErrCodeBadRequest,
			"content is required", nil, reqID)
		return
	}

	// Validate the YAML
	p, err := policy.DecodeYAML([]byte(req.Content))
	if err != nil {
		writeErrorResponse(w, http.StatusBadRequest, ErrCodeBadRequest,
			s.policyYAMLDiagnostic(r, err), nil, reqID)
		return
	}

	// YAML escapes and binary scalars can reveal credentials that were not
	// present in the outer JSON. Inspect before validation can quote a value,
	// and before resolving paths, creating directories, or saving the YAML.
	if !s.admitDecodedRequest(w, r, p, "policy") {
		return
	}

	if err := p.Validate(); err != nil {
		writeErrorResponse(w, http.StatusBadRequest, ErrCodeBadRequest,
			fmt.Sprintf("validation failed: %v", err), nil, reqID)
		return
	}

	// Write the policy file that is actually enforced, not an unconditional
	// home path that would shadow a project-local policy (bd-fresh-eyes-audit
	// .30, same class as handlePolicyAutomationUpdateV1).
	policyPath, _, resolveErr := s.resolvePolicyPath()
	if resolveErr != nil {
		writeErrorResponse(w, http.StatusInternalServerError, ErrCodeInternalError,
			"failed to resolve policy path", nil, reqID)
		return
	}

	// Ensure directory exists
	if err := os.MkdirAll(filepath.Dir(policyPath), 0755); err != nil {
		writeErrorResponse(w, http.StatusInternalServerError, ErrCodeInternalError,
			"failed to create directory", nil, reqID)
		return
	}

	if err := s.writePolicyFile(policyPath, []byte(req.Content), 0644); err != nil {
		writeErrorResponse(w, http.StatusInternalServerError, ErrCodeInternalError,
			"failed to write policy file", nil, reqID)
		return
	}

	blocked, approval, allowed := p.Stats()

	resp := PolicyUpdateResponse{
		PolicyPath: policyPath,
		Stats: PolicyStatsResponse{
			Blocked:  blocked,
			Approval: approval,
			Allowed:  allowed,
		},
	}

	data, err := toJSONMap(resp)
	if err != nil {
		writeErrorResponse(w, http.StatusInternalServerError, ErrCodeInternalError,
			"failed to serialize response", nil, reqID)
		return
	}

	writeSuccessResponse(w, http.StatusOK, data, reqID)
}

// PolicyValidateRequest is the request to validate a policy.
type PolicyValidateRequest struct {
	Content string `json:"content,omitempty"` // YAML content to validate (optional, uses file if not provided)
}

// PolicyValidateResponse is the REST response for policy validation.
type PolicyValidateResponse struct {
	Valid      bool     `json:"valid"`
	PolicyPath string   `json:"policy_path,omitempty"`
	Errors     []string `json:"errors,omitempty"`
	Warnings   []string `json:"warnings,omitempty"`
}

func (s *Server) handlePolicyValidateV1(w http.ResponseWriter, r *http.Request) {
	reqID := requestIDFromContext(r.Context())

	var req PolicyValidateRequest
	if err := decodeOptionalJSONBody(r, &req); err != nil {
		writeErrorResponse(w, http.StatusBadRequest, ErrCodeBadRequest,
			"invalid request body", nil, reqID)
		return
	}

	var errors []string
	var warnings []string
	var policyPath string

	if req.Content != "" {
		// Validate provided content
		p, err := policy.DecodeYAML([]byte(req.Content))
		if err != nil {
			errors = append(errors, s.policyYAMLDiagnostic(r, err))
			data, _ := toJSONMap(PolicyValidateResponse{
				Valid:    false,
				Errors:   errors,
				Warnings: warnings,
			})
			writeSuccessResponse(w, http.StatusOK, data, reqID)
			return
		}

		if !s.admitDecodedRequest(w, r, p, "policy") {
			return
		}

		if p.Version == 0 {
			warnings = append(warnings, "no version specified, defaulting to 1")
		}

		if err := p.Validate(); err != nil {
			errors = append(errors, err.Error())
		}

		blocked, approval, allowed := p.Stats()
		if blocked == 0 && approval == 0 && allowed == 0 {
			warnings = append(warnings, "policy has no rules defined")
		}

		data, _ := toJSONMap(PolicyValidateResponse{
			Valid:    len(errors) == 0,
			Errors:   errors,
			Warnings: warnings,
		})
		writeSuccessResponse(w, http.StatusOK, data, reqID)
		return
	}

	// Validate the policy that is actually enforced, not just the home one.
	var policyExists bool
	policyPath, policyExists, resolveErr := s.resolvePolicyPath()
	if resolveErr != nil {
		writeErrorResponse(w, http.StatusInternalServerError, ErrCodeInternalError,
			"failed to resolve policy path", nil, reqID)
		return
	}

	if !policyExists {
		errors = append(errors, "policy file does not exist")
		data, _ := toJSONMap(PolicyValidateResponse{
			Valid:      false,
			PolicyPath: policyPath,
			Errors:     errors,
		})
		writeSuccessResponse(w, http.StatusOK, data, reqID)
		return
	}

	fileData, err := readBoundedPolicyFile(policyPath)
	if err != nil {
		writeErrorResponse(w, http.StatusInternalServerError, ErrCodeInternalError,
			"cannot read policy file", map[string]interface{}{"policy_path": policyPath}, reqID)
		return
	}

	p, err := policy.DecodeYAML(fileData)
	if err != nil {
		errors = append(errors, s.policyYAMLDiagnostic(r, err))
		data, _ := toJSONMap(PolicyValidateResponse{
			Valid:      false,
			PolicyPath: policyPath,
			Errors:     errors,
		})
		writeSuccessResponse(w, http.StatusOK, data, reqID)
		return
	}

	if p.Version == 0 {
		warnings = append(warnings, "no version specified, defaulting to 1")
	}

	if err := p.Validate(); err != nil {
		errors = append(errors, err.Error())
	}

	blocked, approval, allowed := p.Stats()
	if blocked == 0 && approval == 0 && allowed == 0 {
		warnings = append(warnings, "policy has no rules defined")
	}

	data, _ := toJSONMap(PolicyValidateResponse{
		Valid:      len(errors) == 0,
		PolicyPath: policyPath,
		Errors:     errors,
		Warnings:   warnings,
	})
	writeSuccessResponse(w, http.StatusOK, data, reqID)
}

// PolicyResetResponse is the REST response for policy reset.
type PolicyResetResponse struct {
	PolicyPath string `json:"policy_path"`
	Action     string `json:"action"`
}

func (s *Server) handlePolicyResetV1(w http.ResponseWriter, r *http.Request) {
	reqID := requestIDFromContext(r.Context())

	// Reset the policy file that is actually enforced. Writing defaults to an
	// unconditional home path would leave a project-local policy in place on
	// disk while silently shadowing it, so a "reset" would neither reset the
	// enforced rules nor leave them intact (bd-fresh-eyes-audit .30).
	policyPath, _, resolveErr := s.resolvePolicyPath()
	if resolveErr != nil {
		writeErrorResponse(w, http.StatusInternalServerError, ErrCodeInternalError,
			"failed to resolve policy path", nil, reqID)
		return
	}

	// Create directory if needed
	if err := s.mkdirPolicyDir(filepath.Dir(policyPath)); err != nil {
		writeErrorResponse(w, http.StatusInternalServerError, ErrCodeInternalError,
			"failed to create directory", nil, reqID)
		return
	}

	// Write default policy
	if err := writeDefaultPolicyFile(policyPath); err != nil {
		writeErrorResponse(w, http.StatusInternalServerError, ErrCodeInternalError,
			"failed to write policy file", nil, reqID)
		return
	}

	resp := PolicyResetResponse{
		PolicyPath: policyPath,
		Action:     "reset",
	}

	data, err := toJSONMap(resp)
	if err != nil {
		writeErrorResponse(w, http.StatusInternalServerError, ErrCodeInternalError,
			"failed to serialize response", nil, reqID)
		return
	}

	writeSuccessResponse(w, http.StatusOK, data, reqID)
}

// AutomationGetResponse is the REST response for automation settings.
type AutomationGetResponse struct {
	AutoCommit   bool   `json:"auto_commit"`
	AutoPush     bool   `json:"auto_push"`
	ForceRelease string `json:"force_release"`
}

func (s *Server) handlePolicyAutomationGetV1(w http.ResponseWriter, r *http.Request) {
	reqID := requestIDFromContext(r.Context())

	p, err := s.loadPolicy()
	if err != nil {
		writeErrorResponse(w, http.StatusInternalServerError, ErrCodeInternalError,
			"failed to load policy", nil, reqID)
		return
	}

	resp := AutomationGetResponse{
		AutoCommit:   p.Automation.AutoCommit,
		AutoPush:     p.Automation.AutoPush,
		ForceRelease: p.ForceReleasePolicy(),
	}

	data, err := toJSONMap(resp)
	if err != nil {
		writeErrorResponse(w, http.StatusInternalServerError, ErrCodeInternalError,
			"failed to serialize response", nil, reqID)
		return
	}

	writeSuccessResponse(w, http.StatusOK, data, reqID)
}

// AutomationUpdateRequest is the request to update automation settings.
type AutomationUpdateRequest struct {
	AutoCommit   *bool   `json:"auto_commit,omitempty"`
	AutoPush     *bool   `json:"auto_push,omitempty"`
	ForceRelease *string `json:"force_release,omitempty"`
}

// AutomationUpdateResponse is the REST response for automation update.
type AutomationUpdateResponse struct {
	AutoCommit   bool   `json:"auto_commit"`
	AutoPush     bool   `json:"auto_push"`
	ForceRelease string `json:"force_release"`
	Modified     bool   `json:"modified"`
}

func (s *Server) handlePolicyAutomationUpdateV1(w http.ResponseWriter, r *http.Request) {
	reqID := requestIDFromContext(r.Context())

	var req AutomationUpdateRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeErrorResponse(w, http.StatusBadRequest, ErrCodeBadRequest,
			"invalid request body", nil, reqID)
		return
	}

	// Update the policy file that is actually being ENFORCED. This used to
	// hardcode $HOME/.ntm/policy.yaml and fall back to DefaultPolicy() when
	// absent, while every reader resolves through LoadOrDefault, which
	// prefers the home file but otherwise reads the project-local
	// .ntm/policy.yaml that `ntm setup` creates. Toggling one automation flag
	// therefore wrote a fresh home policy containing nothing but defaults,
	// which then took precedence — silently dropping the project's
	// blocked/approval_required rules from the git/rm wrappers and the
	// PreToolUse hook (bd-fresh-eyes-audit .30).
	policyPath, policyExists, resolveErr := s.resolvePolicyPath()
	if resolveErr != nil {
		writeErrorResponse(w, http.StatusInternalServerError, ErrCodeInternalError,
			"failed to resolve policy path", nil, reqID)
		return
	}

	var p *policy.Policy
	var err error
	if policyExists {
		p, err = policy.Load(policyPath)
		if err != nil {
			writeErrorResponse(w, http.StatusInternalServerError, ErrCodeInternalError,
				"failed to load policy", nil, reqID)
			return
		}
	} else {
		p = policy.DefaultPolicy()
	}

	// Apply changes
	modified := false
	if req.AutoCommit != nil && *req.AutoCommit != p.Automation.AutoCommit {
		p.Automation.AutoCommit = *req.AutoCommit
		modified = true
	}
	if req.AutoPush != nil && *req.AutoPush != p.Automation.AutoPush {
		p.Automation.AutoPush = *req.AutoPush
		modified = true
	}
	if req.ForceRelease != nil {
		switch *req.ForceRelease {
		case "never", "approval", "auto":
			if *req.ForceRelease != p.Automation.ForceRelease {
				p.Automation.ForceRelease = *req.ForceRelease
				modified = true
			}
		default:
			writeErrorResponse(w, http.StatusBadRequest, ErrCodeBadRequest,
				fmt.Sprintf("invalid force_release value: %q (must be never, approval, or auto)", *req.ForceRelease), nil, reqID)
			return
		}
	}

	if modified {
		// Ensure directory exists
		if err := os.MkdirAll(filepath.Dir(policyPath), 0755); err != nil {
			writeErrorResponse(w, http.StatusInternalServerError, ErrCodeInternalError,
				"failed to create directory", nil, reqID)
			return
		}

		// Generate and write policy
		content := generatePolicyYAMLFromPolicy(p)
		if err := s.writePolicyFile(policyPath, []byte(content), 0644); err != nil {
			writeErrorResponse(w, http.StatusInternalServerError, ErrCodeInternalError,
				"failed to write policy", nil, reqID)
			return
		}
	}

	resp := AutomationUpdateResponse{
		AutoCommit:   p.Automation.AutoCommit,
		AutoPush:     p.Automation.AutoPush,
		ForceRelease: p.ForceReleasePolicy(),
		Modified:     modified,
	}

	data, err := toJSONMap(resp)
	if err != nil {
		writeErrorResponse(w, http.StatusInternalServerError, ErrCodeInternalError,
			"failed to serialize response", nil, reqID)
		return
	}

	writeSuccessResponse(w, http.StatusOK, data, reqID)
}

// Approval is the REST/WS representation of a durable approval record. It is
// a view over internal/state.Approval (field names kept for API stability:
// "requestor" maps to state's RequestedBy, "slb_required" to RequiresSLB).
type Approval struct {
	ID          string    `json:"id"`
	Action      string    `json:"action"`       // The action requiring approval
	Resource    string    `json:"resource"`     // The resource being acted on
	Requestor   string    `json:"requestor"`    // Who requested the action
	Reason      string    `json:"reason"`       // Why approval is needed
	SLBRequired bool      `json:"slb_required"` // Whether SLB two-person approval is needed
	Status      string    `json:"status"`       // pending, approved, denied, expired, consumed
	CreatedAt   time.Time `json:"created_at"`
	ExpiresAt   time.Time `json:"expires_at"`
	ApprovedBy  string    `json:"approved_by,omitempty"`
	ApprovedAt  time.Time `json:"approved_at,omitempty"`
	// SLBApprovalPolicy and SLBAssurance are the evidence slb 0.6+ recorded
	// with a decision taken from an slb review. Assurance "same_host" is slb's
	// low-assurance same-host peer review, not independent authorization.
	// Both are absent for native decisions and older slb.
	SLBApprovalPolicy string `json:"slb_approval_policy,omitempty"`
	SLBAssurance      string `json:"slb_assurance,omitempty"`
}

// approvalFromState converts a durable approval record to its REST shape.
func approvalFromState(a *state.Approval) Approval {
	evidence := approvalpkg.DecisionSLBEvidence(a)
	out := Approval{
		ID:                a.ID,
		Action:            a.Action,
		Resource:          a.Resource,
		Requestor:         a.RequestedBy,
		Reason:            a.Reason,
		SLBRequired:       a.RequiresSLB,
		Status:            string(a.Status),
		CreatedAt:         a.CreatedAt,
		ExpiresAt:         a.ExpiresAt,
		ApprovedBy:        a.ApprovedBy,
		SLBApprovalPolicy: evidence.ApprovalPolicy,
		SLBAssurance:      evidence.Assurance,
	}
	if a.ApprovedAt != nil {
		out.ApprovedAt = *a.ApprovedAt
	}
	return out
}

// approvalEngine returns the durable approval engine backed by the server's
// state store — the SAME store `ntm approve` and the force-release gate use,
// so approvals created over HTTP are visible to the CLI workflow and vice
// versa (bd-d2uxt, closing the disconnect noted in bd-2y2on).
//
// Returns nil when the server was constructed without a state store; approval
// endpoints then fail closed with 503 rather than falling back to
// process-local memory.
func (s *Server) approvalEngine() *approvalpkg.Engine {
	s.approvalEngOnce.Do(func() {
		if s.stateStore == nil {
			return
		}
		cfg := approvalpkg.DefaultConfig()
		// The HTTP surface must not shell out to the external `slb` binary
		// from a request handler (blocking, non-hermetic). The internal
		// two-person rule is still enforced: RequiresSLB is recorded on the
		// durable record and Engine.Approve rejects self-approval.
		cfg.EnableSLB = false
		s.approvalEng = approvalpkg.New(s.stateStore, nil, s.eventBus, cfg)
	})
	return s.approvalEng
}

// requireApprovalEngine fetches the engine or writes a 503 and returns nil.
func (s *Server) requireApprovalEngine(w http.ResponseWriter, reqID string) *approvalpkg.Engine {
	eng := s.approvalEngine()
	if eng == nil {
		writeErrorResponse(w, http.StatusServiceUnavailable, ErrCodeServiceUnavail,
			"approval store unavailable: server started without a state store", nil, reqID)
	}
	return eng
}

// approvalIdentity resolves the acting principal recorded on approval
// records created or decided over HTTP.
//
// Identity mapping (documented for bd-d2uxt): the authenticated principal
// from the RBAC context is authoritative — for OIDC/mTLS that is the token's
// sub/user_id/email claim. In local mode there are no claims and the
// middleware records "anonymous"; direct callers may have no RBAC context at
// all. In both of those cases we fall back to the CLI's NTM_USER || USER
// precedent (see internal/cli/approve.go getCurrentApprover) so serve-side
// decisions land in the same identity space as `ntm approve` on this host.
// Like the CLI trail, the fallback is asserted, not authenticated.
func approvalIdentity(r *http.Request) string {
	if rc := RoleFromContext(r.Context()); rc != nil && rc.UserID != "" && rc.UserID != "anonymous" {
		return rc.UserID
	}
	if user := os.Getenv("NTM_USER"); user != "" {
		return user
	}
	if user := os.Getenv("USER"); user != "" {
		return user
	}
	return "unknown"
}

func (s *Server) httpActorProvenance(r *http.Request) string {
	if rc := RoleFromContext(r.Context()); rc != nil && rc.UserID != "" && rc.UserID != "anonymous" {
		mode := string(s.auth.Mode)
		if mode == "" {
			mode = string(AuthModeLocal)
		}
		return fmt.Sprintf("auth=%s;principal=%s", mode, strings.NewReplacer(";", "_", "=", "_").Replace(rc.UserID))
	}
	// Do not trust unauthenticated client headers (e.g. X-SLB-Session-ID or
	// X-TMUX-Pane) to fabricate distinct provenance on local HTTP requests.
	return fmt.Sprintf("http_local=1;uid=%d", os.Getuid())
}

// writeApprovalActionError maps engine failures onto the HTTP statuses the
// approval API has always used: unknown ID → 404, two-person-rule violation →
// 403, already-decided/expired/raced → 409, anything else → 500.
func writeApprovalActionError(w http.ResponseWriter, err error, reqID string) {
	switch {
	case errors.Is(err, approvalpkg.ErrNotFound):
		writeErrorResponse(w, http.StatusNotFound, ErrCodeNotFound, err.Error(), nil, reqID)
	case errors.Is(err, approvalpkg.ErrSLBSelfApproval):
		writeErrorResponse(w, http.StatusForbidden, ErrCodeForbidden,
			"SLB two-person approval required: approver cannot be the requestor", nil, reqID)
	case errors.Is(err, approvalpkg.ErrExpired),
		errors.Is(err, approvalpkg.ErrNotPending),
		errors.Is(err, approvalpkg.ErrConcurrentDecision):
		writeErrorResponse(w, http.StatusConflict, ErrCodeConflict, err.Error(), nil, reqID)
	default:
		writeErrorResponse(w, http.StatusInternalServerError, ErrCodeInternalError,
			"approval operation failed", nil, reqID)
	}
}

// ApprovalsListResponse is the REST response for approvals list.
type ApprovalsListResponse struct {
	Approvals []Approval `json:"approvals"`
	Count     int        `json:"count"`
}

func (s *Server) handleApprovalsListV1(w http.ResponseWriter, r *http.Request) {
	reqID := requestIDFromContext(r.Context())

	eng := s.requireApprovalEngine(w, reqID)
	if eng == nil {
		return
	}

	// Filter by status
	status := r.URL.Query().Get("status")

	// History returns every durable record newest-first and lazily transitions
	// pending rows past their deadline to expired, so the listing reflects
	// reality without a serve-side sweep.
	records, err := eng.History(r.Context())
	if err != nil {
		writeErrorResponse(w, http.StatusInternalServerError, ErrCodeInternalError,
			"failed to list approvals", nil, reqID)
		return
	}

	result := make([]Approval, 0, len(records))
	for i := range records {
		a := approvalFromState(&records[i])
		if status != "" && a.Status != status {
			continue
		}
		result = append(result, a)
	}

	// Return newest approvals first so the dashboard selection is stable.
	sort.Slice(result, func(i, j int) bool {
		if result[i].CreatedAt.Equal(result[j].CreatedAt) {
			return result[i].ID < result[j].ID
		}
		return result[i].CreatedAt.After(result[j].CreatedAt)
	})

	resp := ApprovalsListResponse{
		Approvals: result,
		Count:     len(result),
	}

	data, err := toJSONMap(resp)
	if err != nil {
		writeErrorResponse(w, http.StatusInternalServerError, ErrCodeInternalError,
			"failed to serialize response", nil, reqID)
		return
	}

	writeSuccessResponse(w, http.StatusOK, data, reqID)
}

func (s *Server) handleApprovalsHistoryV1(w http.ResponseWriter, r *http.Request) {
	reqID := requestIDFromContext(r.Context())

	// Parse limit
	limit := 50
	if l := r.URL.Query().Get("limit"); l != "" {
		if v, err := strconv.Atoi(l); err == nil && v > 0 {
			limit = v
		}
	}

	eng := s.requireApprovalEngine(w, reqID)
	if eng == nil {
		return
	}

	// History is a terminal-state view. Engine.History performs the same lazy
	// expiry transition as the list and get endpoints, so a request that
	// expires while callers only use /history still shows its outcome here.
	records, err := eng.History(r.Context())
	if err != nil {
		writeErrorResponse(w, http.StatusInternalServerError, ErrCodeInternalError,
			"failed to list approval history", nil, reqID)
		return
	}

	result := make([]Approval, 0)
	for i := range records {
		if records[i].Status != state.ApprovalPending {
			result = append(result, approvalFromState(&records[i]))
		}
	}

	// Sort by CreatedAt descending (most recent first)
	sort.Slice(result, func(i, j int) bool {
		return result[i].CreatedAt.After(result[j].CreatedAt)
	})

	// Limit results (take the first N, which are the most recent)
	if len(result) > limit {
		result = result[:limit]
	}

	resp := ApprovalsListResponse{
		Approvals: result,
		Count:     len(result),
	}

	data, err := toJSONMap(resp)
	if err != nil {
		writeErrorResponse(w, http.StatusInternalServerError, ErrCodeInternalError,
			"failed to serialize response", nil, reqID)
		return
	}

	writeSuccessResponse(w, http.StatusOK, data, reqID)
}

func (s *Server) handleApprovalGetV1(w http.ResponseWriter, r *http.Request) {
	reqID := requestIDFromContext(r.Context())

	id := chi.URLParam(r, "id")
	if id == "" {
		writeErrorResponse(w, http.StatusBadRequest, ErrCodeBadRequest,
			"approval ID is required", nil, reqID)
		return
	}

	eng := s.requireApprovalEngine(w, reqID)
	if eng == nil {
		return
	}

	// Check lazily transitions a pending record past its deadline to expired
	// (durably) before returning it.
	record, err := eng.Check(r.Context(), id)
	if err != nil {
		if errors.Is(err, approvalpkg.ErrNotFound) {
			writeErrorResponse(w, http.StatusNotFound, ErrCodeNotFound,
				fmt.Sprintf("approval '%s' not found", id), nil, reqID)
			return
		}
		writeErrorResponse(w, http.StatusInternalServerError, ErrCodeInternalError,
			"failed to load approval", nil, reqID)
		return
	}

	data, err := toJSONMap(approvalFromState(record))
	if err != nil {
		writeErrorResponse(w, http.StatusInternalServerError, ErrCodeInternalError,
			"failed to serialize response", nil, reqID)
		return
	}

	writeSuccessResponse(w, http.StatusOK, data, reqID)
}

// ApprovalDecisionResponse is the REST response for approval decision.
type ApprovalDecisionResponse struct {
	ID       string `json:"id"`
	Status   string `json:"status"`
	Decision string `json:"decision"`
}

func (s *Server) handleApprovalApproveV1(w http.ResponseWriter, r *http.Request) {
	reqID := requestIDFromContext(r.Context())

	id := chi.URLParam(r, "id")
	if id == "" {
		writeErrorResponse(w, http.StatusBadRequest, ErrCodeBadRequest,
			"approval ID is required", nil, reqID)
		return
	}

	eng := s.requireApprovalEngine(w, reqID)
	if eng == nil {
		return
	}

	approver := approvalIdentity(r)
	approveCtx := approvalpkg.WithActorProvenance(r.Context(), s.httpActorProvenance(r))

	// The engine enforces the guarded pending->approved transition (terminal
	// state checked before expiry so a late retry cannot rewrite a resolved
	// record), expiry, and the SLB two-person rule against the durable record.
	if err := eng.Approve(approveCtx, id, approver); err != nil {
		writeApprovalActionError(w, err, reqID)
		return
	}

	log.Printf("Approval %s approved by %s", id, approver)
	// WS push sourced from the durable transition: published only after
	// Engine.Approve has committed pending->approved to state.db.
	s.publishApprovalEvent("approval.resolved", map[string]interface{}{
		"approval_id": id,
		"decision":    "approved",
		"approved_by": approver,
	})

	resp := ApprovalDecisionResponse{
		ID:       id,
		Status:   string(state.ApprovalApproved),
		Decision: "approved",
	}

	data, err := toJSONMap(resp)
	if err != nil {
		writeErrorResponse(w, http.StatusInternalServerError, ErrCodeInternalError,
			"failed to serialize response", nil, reqID)
		return
	}

	writeSuccessResponse(w, http.StatusOK, data, reqID)
}

func (s *Server) handleApprovalDenyV1(w http.ResponseWriter, r *http.Request) {
	reqID := requestIDFromContext(r.Context())

	id := chi.URLParam(r, "id")
	if id == "" {
		writeErrorResponse(w, http.StatusBadRequest, ErrCodeBadRequest,
			"approval ID is required", nil, reqID)
		return
	}

	eng := s.requireApprovalEngine(w, reqID)
	if eng == nil {
		return
	}

	denier := approvalIdentity(r)

	// Optional body: {"reason": "..."} — recorded as the durable denial
	// reason. Absent or malformed bodies are tolerated for compatibility with
	// the historical bodyless deny.
	var denyReq struct {
		Reason string `json:"reason"`
	}
	if r.Body != nil {
		_ = json.NewDecoder(r.Body).Decode(&denyReq)
	}

	// The engine enforces the guarded pending->denied transition (terminal
	// state checked before expiry so a late retry cannot rewrite a resolved
	// record) against the durable record.
	if err := eng.Deny(r.Context(), id, denier, denyReq.Reason); err != nil {
		writeApprovalActionError(w, err, reqID)
		return
	}

	log.Printf("Approval %s denied by %s", id, denier)
	// WS push sourced from the durable transition: published only after
	// Engine.Deny has committed pending->denied to state.db.
	s.publishApprovalEvent("approval.resolved", map[string]interface{}{
		"approval_id": id,
		"decision":    "denied",
		"approved_by": denier,
	})

	resp := ApprovalDecisionResponse{
		ID:       id,
		Status:   string(state.ApprovalDenied),
		Decision: "denied",
	}

	data, err := toJSONMap(resp)
	if err != nil {
		writeErrorResponse(w, http.StatusInternalServerError, ErrCodeInternalError,
			"failed to serialize response", nil, reqID)
		return
	}

	writeSuccessResponse(w, http.StatusOK, data, reqID)
}

// ApprovalRequestRequest is the request to create a new approval request.
type ApprovalRequestRequest struct {
	Action     string `json:"action"`
	Resource   string `json:"resource"`
	Reason     string `json:"reason,omitempty"`
	TTLSeconds int    `json:"ttl_seconds,omitempty"` // Default 3600 (1 hour)
}

// ApprovalRequestResponse is the REST response for creating an approval request.
type ApprovalRequestResponse struct {
	ID          string    `json:"id"`
	Status      string    `json:"status"`
	ExpiresAt   time.Time `json:"expires_at"`
	SLBRequired bool      `json:"slb_required"`
}

func (s *Server) handleApprovalRequestV1(w http.ResponseWriter, r *http.Request) {
	reqID := requestIDFromContext(r.Context())

	var req ApprovalRequestRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeErrorResponse(w, http.StatusBadRequest, ErrCodeBadRequest,
			"invalid request body", nil, reqID)
		return
	}

	if req.Action == "" {
		writeErrorResponse(w, http.StatusBadRequest, ErrCodeBadRequest,
			"action is required", nil, reqID)
		return
	}

	eng := s.requireApprovalEngine(w, reqID)
	if eng == nil {
		return
	}

	requestor := approvalIdentity(r)

	// Check if this action requires SLB approval
	p, policyErr := s.loadPolicy()
	if policyErr != nil {
		writeErrorResponse(w, http.StatusInternalServerError, ErrCodeInternalError,
			"failed to load safety policy", nil, reqID)
		return
	}
	slbRequired := p.NeedsSLBApproval(req.Action)

	// Default TTL 1 hour, capped at 24 hours (matching the engine's default
	// expiry ceiling for HTTP-created requests).
	ttl := 3600
	if req.TTLSeconds > 0 {
		ttl = req.TTLSeconds
		if ttl > 86400 {
			ttl = 86400
		}
	}

	record, err := eng.Request(approvalpkg.WithActorProvenance(r.Context(), s.httpActorProvenance(r)), approvalpkg.RequestParams{
		Action:      req.Action,
		Resource:    req.Resource,
		Reason:      req.Reason,
		RequestedBy: requestor,
		RequiresSLB: slbRequired,
		ExpiresIn:   time.Duration(ttl) * time.Second,
	})
	if err != nil {
		writeErrorResponse(w, http.StatusInternalServerError, ErrCodeInternalError,
			"failed to create approval request", nil, reqID)
		return
	}
	snapshot := approvalFromState(record)
	SetAuditApproval(r, snapshot.ID)

	log.Printf("Approval request %s created by %s for action '%s'", snapshot.ID, requestor, req.Action)
	// WS push sourced from the durable insert: published only after
	// Engine.Request has persisted the record to state.db. The record is now
	// visible to `ntm approve list` as well.
	s.publishApprovalEvent("approval.requested", map[string]interface{}{
		"approval_id":  snapshot.ID,
		"action":       snapshot.Action,
		"resource":     snapshot.Resource,
		"requestor":    snapshot.Requestor,
		"reason":       snapshot.Reason,
		"slb_required": snapshot.SLBRequired,
		"status":       snapshot.Status,
		"expires_at":   snapshot.ExpiresAt.Format(time.RFC3339Nano),
		"requested_at": snapshot.CreatedAt.Format(time.RFC3339Nano),
	})

	resp := ApprovalRequestResponse{
		ID:          snapshot.ID,
		Status:      snapshot.Status,
		ExpiresAt:   snapshot.ExpiresAt,
		SLBRequired: slbRequired,
	}

	data, err := toJSONMap(resp)
	if err != nil {
		writeErrorResponse(w, http.StatusInternalServerError, ErrCodeInternalError,
			"failed to serialize response", nil, reqID)
		return
	}

	writeSuccessResponse(w, http.StatusOK, data, reqID)
}

func (s *Server) publishApprovalEvent(eventType string, payload map[string]interface{}) {
	if s.wsHub == nil {
		return
	}
	s.wsHub.Publish("approvals:*", eventType, payload)
}

// Helper functions

func safetyFileExists(path string) bool {
	_, err := os.Stat(path)
	return err == nil
}

// installWrapperFile writes an executable safety wrapper.
//
// Taint scanners flag the os.WriteFile below as "request-derived path reaches
// a file write sink" via an id -> approval -> approvalCopy trace. That trace
// is a false positive, verified 2026-08-04 (bd-7hcy1): approvalCopy is a
// value copy of an in-memory approval record that flows only into toJSONMap
// and out through the HTTP response — it never reaches a path. Every caller
// of this function passes a path built entirely from server-side constants
// rooted at os.UserHomeDir (~/.ntm/bin/git, ~/.ntm/bin/rm, and
// ~/.claude/hooks/PreToolUse/ntm-safety.sh); the only request-derived input
// on that path is the `force` boolean, and `content` is a package-level
// script constant. The 0755 mode is required because these are wrappers the
// shell must execute.
//
// If a caller is ever added that derives any part of `path` from a request,
// this function must first confine it (filepath.Rel containment against the
// intended install root) — an attacker-chosen path here writes an executable.
func installWrapperFile(path, content string, force bool) error {
	if err := rejectSafetySymlinkTarget(path); err != nil {
		return err
	}
	if safetyFileExists(path) && !force {
		return fmt.Errorf("%w: %s already exists (use force=true to overwrite)", errSafetyFileExists, path)
	}

	if err := util.AtomicWriteFile(path, []byte(content), 0755); err != nil {
		return fmt.Errorf("writing %s: %w", path, err)
	}

	return nil
}

func (s *Server) writePolicyFile(path string, content []byte, mode os.FileMode) error {
	if err := rejectSafetySymlinkTarget(path); err != nil {
		return err
	}
	if s.policyWriteFile != nil {
		return s.policyWriteFile(path, content, mode)
	}
	if mode == 0 || mode == 0644 {
		mode = 0600
	}
	return util.AtomicWriteFile(path, content, mode)
}

func (s *Server) mkdirPolicyDir(path string) error {
	if s.policyMkdirAll != nil {
		return s.policyMkdirAll(path, 0755)
	}
	return os.MkdirAll(path, 0755)
}

func writeDefaultPolicyFile(path string) error {
	if err := rejectSafetySymlinkTarget(path); err != nil {
		return err
	}
	return util.AtomicWriteFile(path, []byte(policy.DefaultPolicyYAML()), 0600)
}

func generatePolicyYAMLFromPolicy(p *policy.Policy) string {
	var sb strings.Builder

	sb.WriteString("# NTM Policy Configuration\n")
	sb.WriteString(fmt.Sprintf("version: %d\n\n", p.Version))

	sb.WriteString("automation:\n")
	sb.WriteString(fmt.Sprintf("  auto_commit: %v\n", p.Automation.AutoCommit))
	sb.WriteString(fmt.Sprintf("  auto_push: %v\n", p.Automation.AutoPush))
	sb.WriteString(fmt.Sprintf("  force_release: %s\n\n", p.ForceReleasePolicy()))

	if len(p.Allowed) > 0 {
		sb.WriteString("allowed:\n")
		for _, r := range p.Allowed {
			sb.WriteString(fmt.Sprintf("  - pattern: '%s'\n", safetyEscapeYAMLSingleQuote(r.Pattern)))
			if r.Reason != "" {
				sb.WriteString(fmt.Sprintf("    reason: \"%s\"\n", safetyEscapeYAMLDoubleQuote(r.Reason)))
			}
		}
		sb.WriteString("\n")
	}

	if len(p.Blocked) > 0 {
		sb.WriteString("blocked:\n")
		for _, r := range p.Blocked {
			sb.WriteString(fmt.Sprintf("  - pattern: '%s'\n", safetyEscapeYAMLSingleQuote(r.Pattern)))
			if r.Reason != "" {
				sb.WriteString(fmt.Sprintf("    reason: \"%s\"\n", safetyEscapeYAMLDoubleQuote(r.Reason)))
			}
		}
		sb.WriteString("\n")
	}

	if len(p.ApprovalRequired) > 0 {
		sb.WriteString("approval_required:\n")
		for _, r := range p.ApprovalRequired {
			sb.WriteString(fmt.Sprintf("  - pattern: '%s'\n", safetyEscapeYAMLSingleQuote(r.Pattern)))
			if r.Reason != "" {
				sb.WriteString(fmt.Sprintf("    reason: \"%s\"\n", safetyEscapeYAMLDoubleQuote(r.Reason)))
			}
			if r.SLB {
				sb.WriteString("    slb: true\n")
			}
		}
	}

	return sb.String()
}

func safetyEscapeYAMLSingleQuote(s string) string {
	return strings.ReplaceAll(s, "'", "''")
}

func safetyEscapeYAMLDoubleQuote(s string) string {
	s = strings.ReplaceAll(s, "\\", "\\\\")
	s = strings.ReplaceAll(s, "\"", "\\\"")
	s = strings.ReplaceAll(s, "\n", "\\n")
	s = strings.ReplaceAll(s, "\r", "\\r")
	s = strings.ReplaceAll(s, "\t", "\\t")
	return s
}

// handlePolicyDecisionsV1 handles GET /api/v1/policy/decisions.
func (s *Server) handlePolicyDecisionsV1(w http.ResponseWriter, r *http.Request) {
	reqID := requestIDFromContext(r.Context())
	if s.stateStore == nil {
		writeErrorResponse(w, http.StatusServiceUnavailable, ErrCodeServiceUnavail, "state store not available", nil, reqID)
		return
	}

	q := r.URL.Query()
	limit := 100
	if rawLimit := strings.TrimSpace(q.Get("limit")); rawLimit != "" {
		parsed, err := strconv.Atoi(rawLimit)
		if err != nil || parsed <= 0 {
			writeErrorResponse(w, http.StatusBadRequest, ErrCodeBadRequest, "invalid limit parameter", nil, reqID)
			return
		}
		limit = parsed
	}

	output, err := robot.GetPolicyDecisionsForStore(s.stateStore, robot.PolicyDecisionsOptions{
		EntityType: strings.TrimSpace(q.Get("entity_type")),
		EntityID:   strings.TrimSpace(q.Get("entity_id")),
		Limit:      limit,
	})
	if err != nil {
		writeErrorResponse(w, http.StatusInternalServerError, ErrCodeInternalError, err.Error(), nil, reqID)
		return
	}
	if !output.Success {
		writeErrorResponse(w, http.StatusInternalServerError, output.ErrorCode, output.Error, nil, reqID)
		return
	}

	data, err := toJSONMap(output)
	if err != nil {
		writeErrorResponse(w, http.StatusInternalServerError, ErrCodeInternalError, "failed to encode policy decisions", map[string]interface{}{
			"error": err.Error(),
		}, reqID)
		return
	}
	if reqID != "" {
		data["request_id"] = reqID
	}
	writeJSON(w, http.StatusOK, data)
}
