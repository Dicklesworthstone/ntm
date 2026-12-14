package agentmail

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/Dicklesworthstone/ntm/internal/tmux"
	"github.com/Dicklesworthstone/ntm/internal/util"
)

// SessionAgentInfo tracks the registered agent identity for a session.
type SessionAgentInfo struct {
	AgentName  string `json:"agent_name"`
	ProjectKey string `json:"project_key"`
	// RegistrationToken is the server-issued token for this identity.
	// Persisting it lets a later ntm process re-claim the same agent name
	// instead of being rejected by a server that requires token auth for
	// re-registration.
	RegistrationToken string    `json:"registration_token,omitempty"`
	RegisteredAt      time.Time `json:"registered_at"`
	LastActiveAt      time.Time `json:"last_active_at"`
}

// sanitizeRegex is precompiled for performance (used by sanitizeSessionName)
var sanitizeRegex = regexp.MustCompile(`[^a-zA-Z0-9]+`)

// sanitizeSessionName converts a session name to a valid agent name component.
// Replaces non-alphanumeric chars with underscores, lowercases.
func sanitizeSessionName(name string) string {
	sanitized := sanitizeRegex.ReplaceAllString(name, "_")
	sanitized = strings.Trim(sanitized, "_")
	sanitized = strings.ToLower(sanitized)
	if sanitized == "" {
		// Fallback to hex encoding if sanitization stripped everything
		return fmt.Sprintf("hex_%x", []byte(name))
	}
	return sanitized
}

// getSessionsBaseDir returns the base directory for storing session data.
func getSessionsBaseDir() string {
	configDir, err := os.UserConfigDir()
	if err != nil {
		home, err := os.UserHomeDir()
		if err != nil {
			home = os.Getenv("HOME")
			if home == "" {
				home = os.TempDir()
			}
		}
		configDir = filepath.Join(home, ".config")
	}
	return filepath.Join(configDir, "ntm", "sessions")
}

func validateSessionStorageName(sessionName string) error {
	if err := tmux.ValidateSessionName(sessionName); err != nil {
		return fmt.Errorf("invalid session name: %w", err)
	}
	return nil
}

func canonicalCleanProjectKey(projectKey string) string {
	canonical := CanonicalProjectKey(projectKey)
	if canonical == "" {
		return ""
	}
	return filepath.Clean(canonical)
}

func primaryProjectSlug(projectKey string) string {
	canonical := canonicalCleanProjectKey(projectKey)
	if canonical != "" {
		projectKey = canonical
	}
	slug := ProjectSlugFromPath(projectKey)
	if slug == "" {
		slug = sanitizeSessionName(projectKey)
	}
	return slug
}

func projectSlugCandidates(projectKey string) []string {
	if projectKey == "" {
		return nil
	}

	candidates := []string{}
	seen := make(map[string]struct{})
	canonical := canonicalCleanProjectKey(projectKey)
	rawSlugs := []string{
		primaryProjectSlug(projectKey),
		ProjectSlugFromPath(projectKey),
		legacyProjectSlugFromPath(canonical),
		legacyProjectSlugFromPath(projectKey),
		sanitizeSessionName(canonical),
		sanitizeSessionName(projectKey),
	}
	for _, slug := range rawSlugs {
		if slug == "" {
			continue
		}
		if _, ok := seen[slug]; ok {
			continue
		}
		seen[slug] = struct{}{}
		candidates = append(candidates, slug)
	}
	return candidates
}

// sessionAgentPath returns the path to the session's agent.json file.
// The path is namespaced by project slug to avoid collisions when
// the same tmux session name is reused across different projects.
// If projectKey is empty, we fall back to the legacy path (no slug)
// for backward compatibility.
func sessionAgentPath(sessionName, projectKey string) string {
	base := filepath.Join(getSessionsBaseDir(), sessionName)
	if projectKey != "" {
		slug := primaryProjectSlug(projectKey)
		base = filepath.Join(base, slug)
	}
	return filepath.Join(base, "agent.json")
}

func sessionArtifactPaths(sessionName, projectKey, fileName string, includeSubdirs bool) ([]string, error) {
	if err := validateSessionStorageName(sessionName); err != nil {
		return nil, err
	}

	base := filepath.Join(getSessionsBaseDir(), sessionName)
	var paths []string
	seen := make(map[string]struct{})
	addPath := func(path string) {
		if path == "" {
			return
		}
		path = filepath.Clean(path)
		if _, ok := seen[path]; ok {
			return
		}
		seen[path] = struct{}{}
		paths = append(paths, path)
	}

	if projectKey != "" {
		for _, slug := range projectSlugCandidates(projectKey) {
			addPath(filepath.Join(base, slug, fileName))
		}
	}
	addPath(filepath.Join(base, fileName))
	if !includeSubdirs {
		return paths, nil
	}

	entries, err := os.ReadDir(base)
	if err != nil {
		if os.IsNotExist(err) {
			return paths, nil
		}
		return nil, fmt.Errorf("reading session directory: %w", err)
	}
	for _, entry := range entries {
		if !entry.IsDir() {
			continue
		}
		addPath(filepath.Join(base, entry.Name(), fileName))
	}

	return paths, nil
}

// LoadSessionAgent loads the agent info for a session, if it exists.
func LoadSessionAgent(sessionName, projectKey string) (*SessionAgentInfo, error) {
	paths, err := sessionArtifactPaths(sessionName, projectKey, "agent.json", projectKey != "")
	if err != nil {
		return nil, err
	}

	for _, path := range paths {
		data, err := os.ReadFile(path)
		if err == nil {
			var info SessionAgentInfo
			if err := json.Unmarshal(data, &info); err != nil {
				return nil, fmt.Errorf("parsing session agent: %w", err)
			}
			if projectKey != "" && !ProjectKeysEquivalent(info.ProjectKey, projectKey) {
				continue
			}
			return &info, nil
		}
		if !os.IsNotExist(err) {
			return nil, fmt.Errorf("reading session agent: %w", err)
		}
	}
	return nil, nil
}

// LoadBestSessionAgent loads the strongest available session agent artifact for
// a session, preferring any provided project keys but falling back to the best
// locally stored candidate when the first lookup misses.
func LoadBestSessionAgent(sessionName string, projectKeys ...string) (*SessionAgentInfo, error) {
	if err := validateSessionStorageName(sessionName); err != nil {
		return nil, err
	}

	for _, projectKey := range projectKeys {
		projectKey = strings.TrimSpace(projectKey)
		if projectKey == "" {
			continue
		}
		info, err := LoadSessionAgent(sessionName, projectKey)
		if err != nil || info != nil {
			return info, err
		}
	}

	paths, err := sessionArtifactPaths(sessionName, "", "agent.json", true)
	if err != nil {
		return nil, err
	}

	var best *SessionAgentInfo
	bestScore := -1
	var firstErr error
	for _, path := range paths {
		data, err := os.ReadFile(path)
		if err != nil {
			if !os.IsNotExist(err) && firstErr == nil {
				firstErr = fmt.Errorf("reading session agent: %w", err)
			}
			continue
		}

		var info SessionAgentInfo
		if err := json.Unmarshal(data, &info); err != nil {
			if firstErr == nil {
				firstErr = fmt.Errorf("parsing session agent: %w", err)
			}
			continue
		}

		score := util.ProjectDirScore(info.ProjectKey)
		if best == nil || score > bestScore ||
			(score == bestScore && info.LastActiveAt.After(best.LastActiveAt)) ||
			(score == bestScore && info.LastActiveAt.Equal(best.LastActiveAt) && info.RegisteredAt.After(best.RegisteredAt)) {
			copyInfo := info
			best = &copyInfo
			bestScore = score
		}
	}

	if best != nil {
		return best, nil
	}

	return nil, firstErr
}

// SaveSessionAgent saves the agent info for a session.
func SaveSessionAgent(sessionName, projectKey string, info *SessionAgentInfo) error {
	if err := validateSessionStorageName(sessionName); err != nil {
		return err
	}
	path := sessionAgentPath(sessionName, projectKey)
	dir := filepath.Dir(path)

	// Ensure directory exists
	if err := os.MkdirAll(dir, 0700); err != nil {
		return fmt.Errorf("creating session directory: %w", err)
	}

	data, err := json.MarshalIndent(info, "", "  ")
	if err != nil {
		return fmt.Errorf("marshaling session agent: %w", err)
	}

	// Atomic write with restrictive permissions (0600) since it may contain sensitive info
	if err := util.AtomicWriteFile(path, data, 0600); err != nil {
		return fmt.Errorf("writing session agent: %w", err)
	}

	return nil
}

// RegisterSessionAgent registers a session as an agent with Agent Mail.
// The required registration calls double as the availability probe: the full
// health_check diagnostic is deliberately not used here because assembling
// its snapshot can be slower than ordinary identity operations on a loaded
// server, which would suppress registration while the server is healthy.
// Returns the agent info on success or an error on failure.
func (c *Client) RegisterSessionAgent(ctx context.Context, sessionName, workingDir string) (*SessionAgentInfo, error) {
	// Ensure the project first, even when local session metadata already
	// exists: Agent Mail may have rebuilt its database from the archive since
	// the last NTM run, and this lightweight required call is also the
	// reachability probe.
	project, err := c.EnsureRegistrationProject(ctx, workingDir)
	if err != nil {
		return nil, fmt.Errorf("ensuring project: %w", err)
	}

	// Check if already registered
	existing, err := LoadSessionAgent(sessionName, workingDir)
	if err != nil {
		return nil, err
	}

	// If already registered with same project (including symlink aliases), just update activity
	if existing != nil && ProjectKeysEquivalent(existing.ProjectKey, workingDir) && existing.AgentName != "" {
		// Prime the client's token cache with the persisted token so the
		// re-register call below authenticates as the existing identity.
		if existing.RegistrationToken != "" {
			c.SetRegistrationToken(workingDir, existing.AgentName, existing.RegistrationToken)
		}
		// Update activity on server (re-register updates last_active_ts)
		agent, serverErr := c.RegisterAgent(ctx, RegisterAgentOptions{
			ExpectedProjectID: project.ID,
			ProjectKey:        workingDir,
			Program:           "ntm",
			Model:             "coordinator",
			Name:              existing.AgentName,
			TaskDescription:   fmt.Sprintf("NTM session coordinator for %s", sessionName),
		})
		if serverErr != nil {
			// Return local state but pass error up so caller can warn
			return existing, fmt.Errorf("updating server activity: %w", serverErr)
		}
		existing.LastActiveAt = time.Now()
		if agent.RegistrationToken != "" {
			existing.RegistrationToken = agent.RegistrationToken
		}
		if err := SaveSessionAgent(sessionName, workingDir, existing); err != nil {
			return nil, err
		}
		return existing, nil
	}

	// Register the agent. Omit Name so the server auto-generates a valid
	// adjective+noun identity; persist it locally so we can reuse it.
	agent, err := c.RegisterAgent(ctx, RegisterAgentOptions{
		ExpectedProjectID: project.ID,
		ProjectKey:        workingDir,
		Program:           "ntm",
		Model:             "coordinator",
		TaskDescription:   fmt.Sprintf("NTM session coordinator for %s", sessionName),
	})
	if err != nil {
		return nil, fmt.Errorf("registering agent: %w", err)
	}

	// Save locally
	info := &SessionAgentInfo{
		AgentName:         agent.Name,
		ProjectKey:        workingDir,
		RegistrationToken: agent.RegistrationToken,
		RegisteredAt:      time.Now(),
		LastActiveAt:      time.Now(),
	}
	if err := SaveSessionAgent(sessionName, workingDir, info); err != nil {
		return nil, err
	}

	return info, nil
}

// UpdateSessionActivity updates the last_active timestamp for a session's agent.
// If Agent Mail is unavailable, update silently fails without blocking.
func (c *Client) UpdateSessionActivity(ctx context.Context, sessionName, projectKey string) error {
	// Load existing agent info
	info, err := LoadSessionAgent(sessionName, projectKey)
	if err != nil {
		return err
	}
	if info == nil {
		return nil // No agent registered
	}

	// Verify project ownership if projectKey provided
	if projectKey != "" && info.ProjectKey != projectKey {
		return nil // Not our agent (silent skip)
	}

	// Update local timestamp
	info.LastActiveAt = time.Now()
	if err := SaveSessionAgent(sessionName, info.ProjectKey, info); err != nil {
		return err
	}

	// Check if Agent Mail is available
	if !c.IsAvailable() {
		return nil // Silently skip server update
	}

	// Prime the client's token cache with the persisted token so the
	// re-register below authenticates as the existing identity on
	// mcp-agent-mail >=2.13 instead of being refused (mirrors the
	// already-registered branch of EnsureSessionAgent).
	if info.RegistrationToken != "" {
		c.SetRegistrationToken(info.ProjectKey, info.AgentName, info.RegistrationToken)
	}

	// Re-register to update last_active_ts on server
	agent, err := c.RegisterAgent(ctx, RegisterAgentOptions{
		ProjectKey:      info.ProjectKey,
		Program:         "ntm",
		Model:           "coordinator",
		Name:            info.AgentName,
		TaskDescription: fmt.Sprintf("NTM session coordinator for %s", sessionName),
	})
	if err != nil {
		return fmt.Errorf("updating server activity: %w", err)
	}
	// Same rotation hazard as the spawn identity path (ntm#321): re-claiming
	// an existing name can return a replacement credential, and dropping it
	// leaves the persisted token stale for every later process. An empty
	// token in the response means "unchanged" and must not clear the record.
	if agent != nil && agent.RegistrationToken != "" && agent.RegistrationToken != info.RegistrationToken {
		info.RegistrationToken = agent.RegistrationToken
		if err := SaveSessionAgent(sessionName, info.ProjectKey, info); err != nil {
			return fmt.Errorf("persisting rotated registration token: %w", err)
		}
	}
	return nil
}

// SessionAgentRegistry stores the mapping of pane titles/IDs to Agent Mail agent names
// for a session. This enables message routing and reservation management across
// session restarts.
type SessionAgentRegistry struct {
	Revision    uint64            `json:"revision,omitempty"`
	SessionName string            `json:"session_name"`
	ProjectKey  string            `json:"project_key"`
	Agents      map[string]string `json:"agents"`      // pane_title -> agent_name
	PaneIDMap   map[string]string `json:"pane_id_map"` // pane_id -> agent_name (backup)
	// RegistrationTokens maps agent_name -> registration_token returned
	// by create_agent_identity / register_agent on mcp-agent-mail
	// >=2.13. The token must be supplied to identity-scoped MCP calls
	// across process restarts, so we persist it next to the agent_name
	// mapping (ntm#146). Keyed by agent_name (not pane title) so it
	// survives pane renames. `omitempty` + map-pointer treats old
	// registries that predate this field as if no tokens were known.
	RegistrationTokens map[string]string `json:"registration_tokens,omitempty"`
	// PanePIDs records the tmux #{pane_pid} observed for each pane id when its
	// binding was written (pane_id -> pid). tmux reuses pane ids across server
	// restarts, so the pid distinguishes "the pane that registered this name"
	// from "an unrelated pane that later got the same %N". Together with
	// PaneIDMap it lets a later process decide whether a recorded binding is
	// still LIVE instead of trusting a recycled title (ntm#256). Optional:
	// registries written before this field carry no pids (treated as unknown).
	PanePIDs     map[string]int `json:"pane_pids,omitempty"`
	RegisteredAt time.Time      `json:"registered_at"`
	UpdatedAt    time.Time      `json:"updated_at"`
}

// PaneLiveness reports whether a pane id recorded in the registry still refers
// to the pane that registered it. recordedPID is the #{pane_pid} stored at
// registration time, or 0 when unknown. Implementations typically require the
// pane to exist in the session and, when a pid was recorded, to still carry
// that pid.
type PaneLiveness func(paneID string, recordedPID int) bool

// NewSessionAgentRegistry creates a new empty registry.
func NewSessionAgentRegistry(sessionName, projectKey string) *SessionAgentRegistry {
	now := time.Now()
	return &SessionAgentRegistry{
		SessionName:        sessionName,
		ProjectKey:         projectKey,
		Agents:             make(map[string]string),
		PaneIDMap:          make(map[string]string),
		RegistrationTokens: make(map[string]string),
		RegisteredAt:       now,
		UpdatedAt:          now,
	}
}

type hydratedTokenRecord struct {
	projectKey string
	agentName  string
	token      string
}

type hydratedFileStat struct {
	path    string
	modUnix int64
	size    int64
}

type tokenHydrationBaseCache struct {
	baseModUnix     int64
	writeGen        uint64
	scannedAt       time.Time
	tokensByProject map[string][]hydratedTokenRecord
	filesByProject  map[string][]hydratedFileStat
	watchedDirs     []hydratedFileStat
}

const (
	tokenHydrationCacheMinDirs = 64
	tokenHydrationCacheTTL     = 5 * time.Second
	maxTokenHydrationBases     = 64
)

var (
	tokenHydrationMu       sync.RWMutex
	tokenHydrationCache    = map[string]*tokenHydrationBaseCache{}
	tokenHydrationWriteGen atomic.Uint64
)

func tokenHydrationFilesUnchanged(files []hydratedFileStat) bool {
	for _, f := range files {
		info, err := os.Stat(f.path)
		if err != nil || info.ModTime().UnixNano() != f.modUnix || info.Size() != f.size {
			return false
		}
	}
	return true
}

type scannedRegistryCandidate struct {
	subDir     string // empty for direct <sessDir>/agent_registry.json
	path       string
	fileStat   hydratedFileStat
	projectKey string
	cleanProj  string
	tokens     map[string]string
}

func scanTokenHydrationBase(base string, sessionNames []string) (map[string][]hydratedTokenRecord, map[string][]hydratedFileStat, []hydratedFileStat) {
	tokensByProject := make(map[string][]hydratedTokenRecord)
	filesByProject := make(map[string][]hydratedFileStat)
	watchedDirs := make([]hydratedFileStat, 0, len(sessionNames))

	readCandidate := func(subDir, path string) (scannedRegistryCandidate, bool) {
		info, err := os.Stat(path)
		if err != nil || !info.Mode().IsRegular() {
			return scannedRegistryCandidate{}, false
		}
		data, err := os.ReadFile(path)
		if err != nil {
			return scannedRegistryCandidate{}, false
		}
		var registry SessionAgentRegistry
		if err := json.Unmarshal(data, &registry); err != nil || registry.ProjectKey == "" {
			return scannedRegistryCandidate{}, false
		}
		return scannedRegistryCandidate{
			subDir: subDir,
			path:   path,
			fileStat: hydratedFileStat{
				path:    path,
				modUnix: info.ModTime().UnixNano(),
				size:    info.Size(),
			},
			projectKey: registry.ProjectKey,
			cleanProj:  canonicalCleanProjectKey(registry.ProjectKey),
			tokens:     registry.RegistrationTokens,
		}, true
	}

	for _, sessName := range sessionNames {
		if validateSessionStorageName(sessName) != nil {
			continue
		}
		sessDir := filepath.Join(base, sessName)
		sessInfo, err := os.Stat(sessDir)
		if err != nil || !sessInfo.IsDir() {
			continue
		}
		watchedDirs = append(watchedDirs, hydratedFileStat{
			path:    sessDir,
			modUnix: sessInfo.ModTime().UnixNano(),
			size:    sessInfo.Size(),
		})
		dirFile, err := os.Open(sessDir)
		if err != nil {
			continue
		}
		subNames, readErr := dirFile.Readdirnames(-1)
		_ = dirFile.Close()
		if readErr != nil || len(subNames) == 0 {
			continue
		}
		sort.Strings(subNames)

		byProj := make(map[string][]scannedRegistryCandidate, 2)
		for _, sub := range subNames {
			if sub == "agent_registry.json" {
				if cand, ok := readCandidate("", filepath.Join(sessDir, "agent_registry.json")); ok {
					byProj[cand.cleanProj] = append(byProj[cand.cleanProj], cand)
				}
				continue
			}
			subPath := filepath.Join(sessDir, sub)
			if subInfo, statErr := os.Stat(subPath); statErr == nil && subInfo.IsDir() {
				watchedDirs = append(watchedDirs, hydratedFileStat{
					path:    subPath,
					modUnix: subInfo.ModTime().UnixNano(),
					size:    subInfo.Size(),
				})
				if cand, ok := readCandidate(sub, filepath.Join(subPath, "agent_registry.json")); ok {
					byProj[cand.cleanProj] = append(byProj[cand.cleanProj], cand)
				}
			}
		}

		// Select the winning registry per (session, project) using the exact same
		// precedence as LoadSessionAgentRegistry / sessionArtifactPaths:
		// projectSlugCandidates(projectKey) in order -> direct agent_registry.json ->
		// remaining subdirectories alphabetically. Stop at the winning registry even
		// if its registration_tokens map is empty (never resurrect stale legacy tokens),
		// and always record its stat so later edits invalidate the cache.
		for cleanProj, cands := range byProj {
			if len(cands) == 0 {
				continue
			}
			slugs := projectSlugCandidates(cleanProj)
			rankOf := func(subDir string) int {
				for idx, s := range slugs {
					if subDir == s {
						return idx
					}
				}
				if subDir == "" {
					return len(slugs)
				}
				return len(slugs) + 1
			}
			winner := cands[0]
			winnerRank := rankOf(winner.subDir)
			for _, cand := range cands[1:] {
				r := rankOf(cand.subDir)
				if r < winnerRank || (r == winnerRank && cand.subDir < winner.subDir) {
					winner = cand
					winnerRank = r
				}
			}
			filesByProject[cleanProj] = append(filesByProject[cleanProj], winner.fileStat)
			for agentName, token := range winner.tokens {
				if agentName == "" || token == "" {
					continue
				}
				tokensByProject[cleanProj] = append(tokensByProject[cleanProj], hydratedTokenRecord{
					projectKey: winner.projectKey,
					agentName:  agentName,
					token:      token,
				})
			}
		}
	}
	return tokensByProject, filesByProject, watchedDirs
}

// HydrateClientTokensForProject scans every session under the ntm
// sessions base dir for an agent_registry.json that targets the given
// projectKey and pushes each (agent_name, registration_token) pair
// into the Client's per-agent token cache. This lets `ntm mail inbox`,
// `ntm mail send`, and other commands that don't carry session context
// still authenticate as their existing agents on mcp-agent-mail >=2.13
// (ntm#146). Errors enumerating sessions are non-fatal — the function
// just hydrates whatever it can find.
func HydrateClientTokensForProject(c *Client, projectKey string) {
	if c == nil || projectKey == "" {
		return
	}
	base := filepath.Clean(getSessionsBaseDir())
	baseInfo, err := os.Stat(base)
	if err != nil || !baseInfo.IsDir() {
		return
	}
	target := canonicalCleanProjectKey(projectKey)
	baseModUnix := baseInfo.ModTime().UnixNano()
	currentGen := tokenHydrationWriteGen.Load()

	tokenHydrationMu.RLock()
	cached := tokenHydrationCache[base]
	tokenHydrationMu.RUnlock()
	if cached != nil &&
		cached.baseModUnix == baseModUnix &&
		cached.writeGen == currentGen &&
		time.Since(cached.scannedAt) < tokenHydrationCacheTTL &&
		tokenHydrationFilesUnchanged(cached.watchedDirs) &&
		tokenHydrationFilesUnchanged(cached.filesByProject[target]) {
		for _, rec := range cached.tokensByProject[target] {
			c.SetRegistrationToken(rec.projectKey, rec.agentName, rec.token)
		}
		return
	}

	dirFile, err := os.Open(base)
	if err != nil {
		return
	}
	sessionNames, err := dirFile.Readdirnames(-1)
	_ = dirFile.Close()
	if err != nil {
		return
	}
	sort.Strings(sessionNames)

	if len(sessionNames) < tokenHydrationCacheMinDirs {
		tokenHydrationMu.Lock()
		delete(tokenHydrationCache, base)
		tokenHydrationMu.Unlock()
		for _, sessName := range sessionNames {
			registry, err := LoadSessionAgentRegistry(sessName, projectKey)
			if err != nil || registry == nil {
				continue
			}
			if !ProjectKeysEquivalent(registry.ProjectKey, projectKey) {
				continue
			}
			registry.HydrateClientTokens(c)
		}
		return
	}

	tokensByProject, filesByProject, watchedDirs := scanTokenHydrationBase(base, sessionNames)
	tokenHydrationMu.Lock()
	if len(tokenHydrationCache) >= maxTokenHydrationBases {
		clear(tokenHydrationCache)
	}
	tokenHydrationCache[base] = &tokenHydrationBaseCache{
		baseModUnix:     baseModUnix,
		writeGen:        currentGen,
		scannedAt:       time.Now(),
		tokensByProject: tokensByProject,
		filesByProject:  filesByProject,
		watchedDirs:     watchedDirs,
	}
	tokenHydrationMu.Unlock()

	for _, rec := range tokensByProject[target] {
		c.SetRegistrationToken(rec.projectKey, rec.agentName, rec.token)
	}
}

// HydrateSessionAgentTokenForProject supplements registry hydration for a
// named recipient saved only as a session identity. It does not need a live
// tmux session or create a remote identity. Existing registry tokens win;
// otherwise the most recently active matching project/recipient record wins,
// including an empty token that supersedes an older saved credential.
func HydrateSessionAgentTokenForProject(ctx context.Context, c *Client, projectKey, agentName string) error {
	if ctx == nil {
		return errors.New("session identity hydration requires a context")
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	projectKey, agentName = canonicalCleanProjectKey(projectKey), strings.TrimSpace(agentName)
	if c == nil || projectKey == "" || agentName == "" || c.RegistrationToken(projectKey, agentName) != "" {
		return nil
	}
	entries, err := os.ReadDir(getSessionsBaseDir())
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		return fmt.Errorf("read saved mail session identities: %w", err)
	}
	var best *SessionAgentInfo
	for _, entry := range entries {
		if err := ctx.Err(); err != nil {
			return err
		}
		if !entry.IsDir() {
			continue
		}
		info, err := LoadSessionAgent(entry.Name(), projectKey)
		if err != nil || info == nil || info.AgentName != agentName || !ProjectKeysEquivalent(info.ProjectKey, projectKey) {
			continue
		}
		if best == nil || info.LastActiveAt.After(best.LastActiveAt) ||
			(info.LastActiveAt.Equal(best.LastActiveAt) && info.RegisteredAt.After(best.RegisteredAt)) {
			best = info
		}
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if best != nil && best.RegistrationToken != "" {
		c.SetRegistrationToken(projectKey, agentName, best.RegistrationToken)
	}
	return nil
}

// SetRegistrationToken stores the token for an agent on the registry
// (in-memory). Callers must Save() afterwards to persist.
func (r *SessionAgentRegistry) SetRegistrationToken(agentName, token string) {
	if r == nil || agentName == "" {
		return
	}
	if r.RegistrationTokens == nil {
		r.RegistrationTokens = make(map[string]string)
	}
	if token == "" {
		delete(r.RegistrationTokens, agentName)
		return
	}
	r.RegistrationTokens[agentName] = token
}

// RegistrationToken returns the cached token for agent_name, or "".
// Nil-receiver safe.
func (r *SessionAgentRegistry) RegistrationToken(agentName string) string {
	if r == nil {
		return ""
	}
	return r.RegistrationTokens[agentName]
}

// HydrateClientTokens pushes every (agent_name, token) pair in this
// registry into the given Client's per-agent token cache so later
// identity-scoped MCP calls can attach the token automatically. Use
// at startup / after LoadSessionAgentRegistry.
func (r *SessionAgentRegistry) HydrateClientTokens(c *Client) {
	if r == nil || c == nil || r.ProjectKey == "" {
		return
	}
	for agentName, token := range r.RegistrationTokens {
		if agentName == "" || token == "" {
			continue
		}
		c.SetRegistrationToken(r.ProjectKey, agentName, token)
	}
}

// registryPath returns the path to the session's agent registry file.
func registryPath(sessionName, projectKey string) string {
	base := filepath.Join(getSessionsBaseDir(), sessionName)
	if projectKey != "" {
		slug := primaryProjectSlug(projectKey)
		base = filepath.Join(base, slug)
	}
	return filepath.Join(base, "agent_registry.json")
}

// LoadSessionAgentRegistry loads the agent registry for a session, if it exists.
// Returns nil without error if no registry exists.
func LoadSessionAgentRegistry(sessionName, projectKey string) (*SessionAgentRegistry, error) {
	paths, err := sessionArtifactPaths(sessionName, projectKey, "agent_registry.json", projectKey != "")
	if err != nil {
		return nil, err
	}

	for _, path := range paths {
		data, err := os.ReadFile(path)
		if err == nil {
			var registry SessionAgentRegistry
			if err := json.Unmarshal(data, &registry); err != nil {
				return nil, fmt.Errorf("parsing agent registry: %w", err)
			}
			if projectKey != "" && !ProjectKeysEquivalent(registry.ProjectKey, projectKey) {
				continue
			}
			return &registry, nil
		}
		if !os.IsNotExist(err) {
			return nil, fmt.Errorf("reading agent registry: %w", err)
		}
	}
	return nil, nil
}

// LoadBestSessionAgentRegistry loads the strongest available registry for a
// session, preferring any provided project keys but falling back to the best
// locally stored candidate when the first lookup misses.
func LoadBestSessionAgentRegistry(sessionName string, projectKeys ...string) (*SessionAgentRegistry, error) {
	if err := validateSessionStorageName(sessionName); err != nil {
		return nil, err
	}

	for _, projectKey := range projectKeys {
		projectKey = strings.TrimSpace(projectKey)
		if projectKey == "" {
			continue
		}
		registry, err := LoadSessionAgentRegistry(sessionName, projectKey)
		if err != nil || registry != nil {
			return registry, err
		}
	}

	paths, err := sessionArtifactPaths(sessionName, "", "agent_registry.json", true)
	if err != nil {
		return nil, err
	}

	var best *SessionAgentRegistry
	bestScore := -1
	var firstErr error
	for _, path := range paths {
		data, err := os.ReadFile(path)
		if err != nil {
			if !os.IsNotExist(err) && firstErr == nil {
				firstErr = fmt.Errorf("reading agent registry: %w", err)
			}
			continue
		}

		var registry SessionAgentRegistry
		if err := json.Unmarshal(data, &registry); err != nil {
			if firstErr == nil {
				firstErr = fmt.Errorf("parsing agent registry: %w", err)
			}
			continue
		}

		score := util.ProjectDirScore(registry.ProjectKey)
		if best == nil || score > bestScore ||
			(score == bestScore && registry.UpdatedAt.After(best.UpdatedAt)) ||
			(score == bestScore && registry.UpdatedAt.Equal(best.UpdatedAt) && registry.RegisteredAt.After(best.RegisteredAt)) {
			copyRegistry := registry
			best = &copyRegistry
			bestScore = score
		}
	}

	if best != nil {
		return best, nil
	}

	return nil, firstErr
}

// SaveSessionAgentRegistry saves the agent registry for a session.
func SaveSessionAgentRegistry(registry *SessionAgentRegistry) error {
	if registry == nil {
		return fmt.Errorf("cannot save nil registry")
	}
	return mutateSessionAgentRegistry(context.Background(), registry.SessionName, registry.ProjectKey, func(path string, current *SessionAgentRegistry) error {
		if current != nil && current.Revision != registry.Revision {
			return errors.New("agent registry changed; reload before saving")
		}
		if current == nil && registry.Revision != 0 {
			return errors.New("agent registry disappeared; refusing stale replacement")
		}
		return saveSessionAgentRegistryLocked(path, registry)
	})
}

// PaneIdentityBinding pins a registry identity to a specific tmux incarnation.
// Titles remain routing hints; physical pane ID and PID authorize a transfer.
type PaneIdentityBinding struct {
	PaneID    string
	PaneTitle string
	PanePID   int
	AgentName string
}

// This fence is shared by snapshot saves and continuation CAS updates. Atomic
// replacement alone cannot prevent a stale snapshot from undoing a transfer.
func mutateSessionAgentRegistry(ctx context.Context, session, projectKey string, apply func(string, *SessionAgentRegistry) error) error {
	if ctx == nil || apply == nil {
		return errors.New("registry mutation requires context and callback")
	}
	if err := validateSessionStorageName(session); err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	path := registryPath(session, projectKey)
	unlock, err := acquireRegistryFileLock(ctx, path+".lock")
	if err != nil {
		return fmt.Errorf("locking agent registry: %w", err)
	}
	defer unlock()
	if err := ctx.Err(); err != nil {
		return err
	}
	current, err := LoadSessionAgentRegistry(session, projectKey)
	if err != nil {
		return err
	}
	if current != nil && (current.SessionName != session || !ProjectKeysEquivalent(current.ProjectKey, projectKey)) {
		return errors.New("agent registry identity does not match mutation scope")
	}
	return apply(path, current)
}

func saveSessionAgentRegistryLocked(path string, registry *SessionAgentRegistry) error {
	if registry.Revision == ^uint64(0) {
		return errors.New("agent registry revision exhausted")
	}
	copyRegistry := *registry
	copyRegistry.Revision++
	copyRegistry.UpdatedAt = time.Now().UTC()
	data, err := json.MarshalIndent(&copyRegistry, "", "  ")
	if err != nil {
		return fmt.Errorf("marshaling agent registry: %w", err)
	}
	if err := util.AtomicWriteFile(path, data, 0600); err != nil {
		return fmt.Errorf("writing agent registry: %w", err)
	}
	tokenHydrationWriteGen.Add(1)
	registry.Revision = copyRegistry.Revision
	registry.UpdatedAt = copyRegistry.UpdatedAt
	return nil
}

func validateContinuationBindings(current *SessionAgentRegistry, expected, replacement PaneIdentityBinding) (bool, error) {
	oldID, oldOK := BareTmuxPaneID(expected.PaneID)
	newID, newOK := BareTmuxPaneID(replacement.PaneID)
	if !oldOK || !newOK || oldID == newID || expected.PanePID <= 0 || replacement.PanePID <= 0 ||
		strings.TrimSpace(expected.AgentName) == "" || replacement.AgentName != expected.AgentName {
		return false, errors.New("registry continuation requires distinct physical panes, known PIDs, and the same recipient")
	}
	if current == nil {
		return false, errors.New("original agent registry is missing")
	}
	holder := ""
	for paneID, name := range current.PaneIDMap {
		if !strings.EqualFold(strings.TrimSpace(name), strings.TrimSpace(expected.AgentName)) {
			continue
		}
		if holder != "" {
			return false, errors.New("original recipient has multiple physical registry bindings")
		}
		holder = paneID
	}
	titleCount := 0
	for title, name := range current.Agents {
		if strings.EqualFold(strings.TrimSpace(name), strings.TrimSpace(expected.AgentName)) {
			titleCount++
		}
		if title == replacement.PaneTitle && name != "" && name != expected.AgentName {
			return false, errors.New("replacement title belongs to another recipient")
		}
	}
	if titleCount > 1 {
		return false, errors.New("original recipient has multiple registry title aliases")
	}
	if name := current.PaneIDMap[newID]; name != "" {
		if name == expected.AgentName && holder == newID && current.PanePIDs[newID] == replacement.PanePID && current.PaneIDMap[oldID] == "" {
			if replacement.PaneTitle != "" && current.Agents[replacement.PaneTitle] != expected.AgentName {
				return false, errors.New("completed registry continuation no longer has its replacement title")
			}
			return true, nil
		}
		return false, errors.New("replacement pane already has another registry binding")
	}
	if current.PaneIDMap[oldID] != expected.AgentName || current.PanePIDs[oldID] != expected.PanePID {
		return false, errors.New("original pane registry identity changed or lacks a recorded PID")
	}
	return false, nil
}

// PreparePaneContinuationIdentity publishes the original recipient before the
// replacement process boots. It does not move the registry binding, register a
// remote identity, or copy the predecessor's pane-generation receipt. Partial
// writes leave the caller's durable continuation barrier in place.
func PreparePaneContinuationIdentity(ctx context.Context, session, projectKey string, expected, replacement PaneIdentityBinding, aliases ...string) error {
	if strings.TrimSpace(projectKey) == "" {
		return errors.New("continuation identity requires an authoritative project key")
	}
	return mutateSessionAgentRegistry(ctx, session, projectKey, func(_ string, current *SessionAgentRegistry) error {
		if _, err := validateContinuationBindings(current, expected, replacement); err != nil {
			return err
		}
		seen := make(map[string]bool)
		for _, key := range append([]string{projectKey}, aliases...) {
			if err := ctx.Err(); err != nil {
				return err
			}
			key = strings.TrimSpace(key)
			if key == "" || seen[key] {
				continue
			}
			seen[key] = true
			if _, err := WriteIdentity(key, replacement.PaneID, expected.AgentName); err != nil {
				return fmt.Errorf("publish continuation identity: %w", err)
			}
			_ = WriteLegacyCompatIdentity(key, replacement.PaneID, expected.AgentName)
		}
		return nil
	})
}

// RebindSessionAgentPaneContext replaces one exact physical binding after
// verified handoff, preserving the freshest token and unrelated entries. The
// flag also recognizes the same completed rebind for crash-recovery readback.
func RebindSessionAgentPaneContext(ctx context.Context, session, projectKey string, expected, replacement PaneIdentityBinding) (*SessionAgentRegistry, bool, error) {
	var result *SessionAgentRegistry
	applied := false
	err := mutateSessionAgentRegistry(ctx, session, projectKey, func(path string, current *SessionAgentRegistry) error {
		already, err := validateContinuationBindings(current, expected, replacement)
		if err != nil {
			return err
		}
		if !already {
			current.AddAgent(replacement.PaneTitle, replacement.PaneID, expected.AgentName)
			current.SetPanePID(replacement.PaneID, replacement.PanePID)
			if err := saveSessionAgentRegistryLocked(path, current); err != nil {
				return err
			}
		}
		result, applied = current, true
		return nil
	})
	return result, applied, err
}

// AddAgent adds a pane -> agent name mapping to the registry.
func (r *SessionAgentRegistry) AddAgent(paneTitle, paneID, agentName string) {
	if r.Agents == nil {
		r.Agents = make(map[string]string)
	}
	if r.PaneIDMap == nil {
		r.PaneIDMap = make(map[string]string)
	}

	if paneTitle != "" {
		for existingTitle, existingAgent := range r.Agents {
			if existingAgent == agentName && existingTitle != paneTitle {
				delete(r.Agents, existingTitle)
			}
		}
		r.Agents[paneTitle] = agentName
	}
	if paneID != "" {
		for existingPaneID, existingAgent := range r.PaneIDMap {
			if existingAgent == agentName && existingPaneID != paneID {
				delete(r.PaneIDMap, existingPaneID)
				// The pid belonged to the binding we just retired.
				delete(r.PanePIDs, existingPaneID)
			}
		}
		r.PaneIDMap[paneID] = agentName
	}
}

// SetPanePID records the #{pane_pid} observed for paneID when its binding was
// written. A pid <= 0 clears the record (liveness falls back to pane
// existence only).
func (r *SessionAgentRegistry) SetPanePID(paneID string, pid int) {
	if r == nil || paneID == "" {
		return
	}
	if pid <= 0 {
		delete(r.PanePIDs, paneID)
		return
	}
	if r.PanePIDs == nil {
		r.PanePIDs = make(map[string]int)
	}
	r.PanePIDs[paneID] = pid
}

// PanePID returns the pid recorded for paneID, or 0 when none was recorded.
func (r *SessionAgentRegistry) PanePID(paneID string) int {
	if r == nil || r.PanePIDs == nil {
		return 0
	}
	return r.PanePIDs[paneID]
}

// PaneIDForAgent returns the pane id currently bound to agentName, if any.
func (r *SessionAgentRegistry) PaneIDForAgent(agentName string) (string, bool) {
	if r == nil || r.PaneIDMap == nil || agentName == "" {
		return "", false
	}
	for paneID, name := range r.PaneIDMap {
		if name == agentName {
			return paneID, true
		}
	}
	return "", false
}

// paneBindingLive reports whether the binding recorded for paneID is still
// held by a live pane. A nil isLive means the caller cannot observe liveness;
// the binding is then treated as LIVE (occupied) so an unobservable slot is
// never handed to a second pane — the conservative failure is a fresh
// identity, never a shared one.
func (r *SessionAgentRegistry) paneBindingLive(paneID string, isLive PaneLiveness) bool {
	if paneID == "" {
		return false
	}
	if isLive == nil {
		return true
	}
	return isLive(paneID, r.PanePID(paneID))
}

// ResolveForPane decides which registered identity, if any, the pane
// (paneTitle, paneID) should reuse. It returns the agent name, the pane id the
// identity is being recovered from (empty when the name was bound to this very
// pane or to no pane at all), and whether a reuse is allowed.
//
// Resolution order (ntm#256):
//  1. paneID itself is bound -> that name. The stable physical pane id is the
//     primary key; a title is only a hint.
//  2. paneTitle is bound -> that name, but ONLY when the pane currently
//     holding it is dead per isLive. A live holder makes the slot OCCUPIED and
//     the caller must mint a fresh identity instead of re-issuing a running
//     agent's name to a second pane. Dead-slot reuse (same-session respawn
//     after a kill) keeps working exactly as before.
//
// Callers that cannot observe liveness may pass a nil isLive; every recorded
// holder is then treated as live, i.e. titles never trigger reuse.
func (r *SessionAgentRegistry) ResolveForPane(paneTitle, paneID string, isLive PaneLiveness) (name string, recoveredFrom string, ok bool) {
	if r == nil {
		return "", "", false
	}
	if paneID != "" {
		if name, found := r.GetAgentByID(paneID); found && name != "" {
			return name, "", true
		}
	}
	if paneTitle == "" {
		return "", "", false
	}
	name, found := r.GetAgentByTitle(paneTitle)
	if !found || name == "" {
		return "", "", false
	}
	holder, bound := r.PaneIDForAgent(name)
	if !bound || holder == "" || holder == paneID {
		// Title known but no (other) pane on record: nothing can be live.
		return name, "", true
	}
	if r.paneBindingLive(holder, isLive) {
		return "", "", false
	}
	return name, holder, true
}

// OccupiedTitles returns the registry titles whose bound pane is still live
// per isLive. `ntm add` folds these into its next-index derivation so a live
// pane whose title was overwritten by the agent (or the user) still counts as
// occupying its slot (ntm#256). Order is deterministic (sorted).
func (r *SessionAgentRegistry) OccupiedTitles(isLive PaneLiveness) []string {
	if r == nil || len(r.Agents) == 0 {
		return nil
	}
	titles := make([]string, 0, len(r.Agents))
	for title, name := range r.Agents {
		holder, bound := r.PaneIDForAgent(name)
		if !bound {
			continue
		}
		if r.paneBindingLive(holder, isLive) {
			titles = append(titles, title)
		}
	}
	sort.Strings(titles)
	return titles
}

// GetAgentByTitle returns the agent name for a pane title.
func (r *SessionAgentRegistry) GetAgentByTitle(paneTitle string) (string, bool) {
	if r == nil || r.Agents == nil {
		return "", false
	}
	name, ok := r.Agents[paneTitle]
	return name, ok
}

// GetAgentByID returns the agent name for a pane ID.
func (r *SessionAgentRegistry) GetAgentByID(paneID string) (string, bool) {
	if r == nil || r.PaneIDMap == nil {
		return "", false
	}
	name, ok := r.PaneIDMap[paneID]
	return name, ok
}

// GetAgent tries to find an agent by title first, then by ID.
func (r *SessionAgentRegistry) GetAgent(paneTitle, paneID string) (string, bool) {
	if name, ok := r.GetAgentByTitle(paneTitle); ok {
		return name, true
	}
	return r.GetAgentByID(paneID)
}

// Count returns the number of registered agents.
func (r *SessionAgentRegistry) Count() int {
	if r == nil || r.Agents == nil {
		return 0
	}
	return len(r.Agents)
}
