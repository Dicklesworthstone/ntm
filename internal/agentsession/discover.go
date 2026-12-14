// Package agentsession discovers the per-pane agent CLI session ID for a given
// working directory and agent type. This is used by `ntm sessions save` to
// record which provider session ran in each pane so it can later be resumed via
// casr (Cross Agent Session Resumer) or the agent's native `--resume <id>`.
//
// ntm owns the tmux topology capture/restore; per-pane provider-session resume
// is intentionally delegated to casr / native --resume rather than
// reimplementing provider-specific session formats here. This package only
// needs to find the *id* of the most-recent session for a directory; casr does
// the rest.
package agentsession

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"time"

	gopsprocess "github.com/shirou/gopsutil/v4/process"

	processutil "github.com/Dicklesworthstone/ntm/internal/process"
)

// claudeNonAlnumPattern matches every character Claude Code rewrites when it
// derives a project directory name from a cwd. Claude Code's encoder is
// `cwd.replace(/[^a-zA-Z0-9]/g, "-")` — it collapses ALL non-alphanumeric
// characters (including '_', '.', '/', spaces, '+', ':') to '-'.
var claudeNonAlnumPattern = regexp.MustCompile(`[^a-zA-Z0-9]`)

var codexUUIDAtEndPattern = regexp.MustCompile(`(?i)[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$`)

const (
	casrDiscoveryTimeout    = 30 * time.Second
	casrDiscoveryLimit      = 20
	processTreeMaxDepth     = 8
	processTreeFanout       = 64
	processTreeMaxNodes     = 256
	processFilesTimeout     = 2 * time.Second
	processSessionWindow    = 5 * time.Minute
	bindingFreshnessHorizon = processSessionWindow
)

// DiscoverySource identifies how a provider session was bound to a pane.
type DiscoverySource string

const (
	DiscoverySourceProcessTree DiscoverySource = "process_tree"
	DiscoverySourceCASR        DiscoverySource = "casr"
	DiscoverySourceNativeStore DiscoverySource = "native_store"
)

// BindingFreshness describes whether a provider binding is current enough to
// trust as a fresh sample. Stale bindings remain useful for explicit restore
// diagnostics but are never silently presented as fresh evidence.
type BindingFreshness string

const (
	BindingFresh       BindingFreshness = "fresh"
	BindingStale       BindingFreshness = "stale"
	BindingUnavailable BindingFreshness = "unavailable"
)

// Info describes a discovered agent CLI session for a pane.
type Info struct {
	// AgentType is the canonical ntm agent type ("cc", "cod", "gmi", "agy", "omp").
	AgentType string `json:"agent_type"`
	// SessionID is the provider session id (e.g. the Claude Code UUID).
	SessionID string `json:"session_id"`
	// Provider is the casr/native provider name ("claude", "codex", "gemini", "antigravity", "omp").
	Provider string `json:"provider"`
	// SourcePath is the on-disk session file the id was discovered from.
	SourcePath string `json:"-"`
	// UpdatedAt is the modification time of the session file.
	UpdatedAt time.Time `json:"updated_at,omitempty"`
	// Source identifies the discovery mechanism that produced this binding.
	Source DiscoverySource `json:"source,omitempty"`
	// Exact process proof is deliberately not serializable or reconstructible
	// from a saved session ID. Automatic consumers must observe it live.
	processProof *processSessionProof
}

type processSessionProof struct {
	pid       int
	start     string
	sessionID string
	path      string
	file      os.FileInfo
}

// SameProcessSession compares live Claude process-record evidence and checks
// that its transcript path still names the observed regular file. A saved
// binding, argv-only ID or open-file heuristic cannot supply this proof.
func SameProcessSession(before, after *Info) bool {
	verified := func(info *Info) bool {
		return info != nil && info.Provider == "claude" && info.Source == DiscoverySourceProcessTree &&
			info.processProof != nil && info.processProof.pid > 0 && info.processProof.start != "" &&
			info.SessionID != "" && info.SessionID == info.processProof.sessionID &&
			info.SourcePath != "" && info.SourcePath == info.processProof.path &&
			info.processProof.file != nil && info.processProof.file.Mode().IsRegular()
	}
	if !verified(before) || !verified(after) || before.SessionID != after.SessionID || before.SourcePath != after.SourcePath ||
		before.processProof.pid != after.processProof.pid || before.processProof.start != after.processProof.start ||
		!os.SameFile(before.processProof.file, after.processProof.file) {
		return false
	}
	current, err := os.Lstat(after.SourcePath)
	return err == nil && current.Mode().IsRegular() && os.SameFile(after.processProof.file, current)
}

// BindingObservation is a bounded, point-in-time provider-session sample.
// SourcePath remains process-private so status surfaces do not expose local
// transcript locations; session persistence may copy it explicitly when needed.
type BindingObservation struct {
	AgentType       string           `json:"agent_type"`
	SessionID       string           `json:"session_id,omitempty"`
	Provider        string           `json:"provider,omitempty"`
	Source          DiscoverySource  `json:"source,omitempty"`
	ObservedAt      time.Time        `json:"observed_at"`
	SourceUpdatedAt time.Time        `json:"source_updated_at,omitempty"`
	Freshness       BindingFreshness `json:"freshness"`
	Confidence      float64          `json:"confidence"`
	FailureCode     string           `json:"failure_code,omitempty"`
	SourcePath      string           `json:"-"`
}

// ResumeProvider maps an ntm agent type to the casr/provider name used by
// `casr <provider> resume` and `casr -<flag>`. Returns "" for agent types that
// have no provider-session resume path (user panes, editor agents, etc.).
//
// Note: "gmi"/"gemini" (the retired Gemini CLI) and "agy"/"antigravity" (its
// successor, the Antigravity CLI) are DISTINCT providers with distinct on-disk
// session stores under the shared ~/.gemini parent (~/.gemini/tmp for gmi vs
// ~/.gemini/antigravity-cli for agy). They must never be conflated.
func ResumeProvider(agentType string) string {
	switch strings.ToLower(strings.TrimSpace(agentType)) {
	case "cc", "claude", "claude-code", "claudecode":
		return "claude"
	case "cod", "codex":
		return "codex"
	case "gmi", "gemini":
		return "gemini"
	case "agy", "antigravity", "antigravity-cli":
		return "antigravity"
	case "omp", "oh-my-pi", "oh_my_pi", "ohmypi":
		return "omp"
	case "pi", "pi-coding-agent", "pi-cli":
		return "pi"
	default:
		return ""
	}
}

type casrListEnvelope struct {
	Items []casrListItem `json:"items"`
}

type casrListItem struct {
	SessionID    string `json:"session_id"`
	Provider     string `json:"provider"`
	Workspace    string `json:"workspace"`
	Path         string `json:"path"`
	StartedAt    int64  `json:"started_at"`
	LastActiveAt int64  `json:"last_active_at"`
}

// Discoverer resolves provider sessions for one topology capture. Its fallback
// cache prevents a multi-pane save from repeating CASR or native workspace
// scans when process-level discovery is unavailable.
type Discoverer struct {
	homeDir            func() (string, error)
	lookPath           func(string) (string, error)
	runCommand         func(context.Context, string, ...string) ([]byte, error)
	findProcessSession func(context.Context, string, string, string, int) *Info
	findProcessStart   func(int, string) int64
	fallbackCache      map[string]*Info
	casrItemsCache     map[string][]casrListItem
	casrChecked        map[string]bool
	claimedSessions    map[string]bool
}

// NewDiscoverer creates a session discoverer scoped to one capture operation.
func NewDiscoverer() *Discoverer {
	return &Discoverer{
		homeDir:            os.UserHomeDir,
		lookPath:           exec.LookPath,
		runCommand:         runDiscoveryCommand,
		findProcessSession: discoverProcessSession,
		findProcessStart:   agentProcessStartMillis,
		fallbackCache:      make(map[string]*Info),
		casrItemsCache:     make(map[string][]casrListItem),
		casrChecked:        make(map[string]bool),
		claimedSessions:    make(map[string]bool),
	}
}

func runDiscoveryCommand(ctx context.Context, name string, args ...string) ([]byte, error) {
	return exec.CommandContext(ctx, name, args...).Output()
}

// DiscoverContext is the cancellation-aware form of session discovery. External
// commands inherit ctx, and native fallbacks check cancellation between each
// bounded discovery stage.
func (d *Discoverer) DiscoverContext(ctx context.Context, agentType, workDir string, panePID int) *Info {
	if ctx == nil {
		ctx = context.Background()
	}
	if ctx.Err() != nil {
		return nil
	}
	provider := ResumeProvider(agentType)
	if provider == "" {
		return nil
	}

	homeFn := d.homeDir
	if homeFn == nil {
		homeFn = os.UserHomeDir
	}
	home, _ := homeFn()
	if ctx.Err() != nil {
		return nil
	}
	var processStartedAt int64
	if panePID > 0 {
		finder := d.findProcessSession
		if finder == nil {
			finder = discoverProcessSession
		}
		if info := finder(ctx, agentType, provider, home, panePID); info != nil {
			if ctx.Err() != nil {
				return nil
			}
			if info.Source == "" {
				info.Source = DiscoverySourceProcessTree
			}
			if provider == "pi" && info.Source == DiscoverySourceNativeStore && d.isClaimed(provider, info.SessionID) {
				return nil
			}
			d.claim(info)
			return info
		}
		// A pi process can select another store or an explicit session.
		// Never replace a failed process-aware lookup with an unrelated
		// newest transcript from NTM's own environment.
		if provider == "pi" {
			return nil
		}
	}
	if ctx.Err() != nil {
		return nil
	}
	if panePID > 0 {
		startFinder := d.findProcessStart
		if startFinder == nil {
			startFinder = agentProcessStartMillis
		}
		processStartedAt = startFinder(panePID, provider)
		if ctx.Err() != nil {
			return nil
		}
	}
	if workDir == "" {
		return nil
	}

	cleanWorkDir := filepath.Clean(workDir)
	cacheKey := provider + "\x00" + cleanWorkDir
	if panePID > 0 {
		cacheKey += "\x00pid=" + strconv.Itoa(panePID)
	}
	if processStartedAt > 0 {
		cacheKey += "\x00start=" + strconv.FormatInt(processStartedAt, 10)
	}
	if d.fallbackCache == nil {
		d.fallbackCache = make(map[string]*Info)
	}
	if cached, ok := d.fallbackCache[cacheKey]; ok {
		if ctx.Err() != nil {
			return nil
		}
		return cloneInfo(cached)
	}

	var info *Info
	if provider == "codex" || provider == "gemini" {
		info = d.discoverCASR(ctx, agentType, provider, cleanWorkDir, processStartedAt)
	}
	if ctx.Err() != nil {
		return nil
	}
	if info != nil {
		d.claim(info)
		d.fallbackCache[cacheKey] = cloneInfo(info)
		return info
	}
	if home == "" && provider != "pi" {
		d.fallbackCache[cacheKey] = nil
		return nil
	}
	if ctx.Err() != nil {
		return nil
	}

	switch provider {
	case "claude":
		info = discoverClaudeContext(ctx, home, cleanWorkDir)
	case "codex":
		info = discoverCodexContext(ctx, home, cleanWorkDir, d.claimedSessions)
	case "gemini":
		info = discoverGeminiContext(ctx, home, cleanWorkDir, processStartedAt, d.claimedSessions)
	case "antigravity":
		info = discoverAntigravityContext(ctx, home, cleanWorkDir)
	case "omp":
		info = discoverOmpContext(ctx, home, cleanWorkDir, d.claimedSessions)
	case "pi":
		info = newestPiSession(ctx, piSessionRoots(home, cleanWorkDir, os.Getenv, ""), cleanWorkDir, d.claimedSessions)
	}
	if ctx.Err() != nil {
		return nil
	}
	if info != nil && info.Source == "" {
		info.Source = DiscoverySourceNativeStore
	}
	d.claim(info)
	d.fallbackCache[cacheKey] = cloneInfo(info)
	return info
}

// ObserveBinding samples one provider binding with explicit evidence quality.
// A missing or cancelled lookup is represented as unavailable rather than an
// ambiguous empty successful result.
func (d *Discoverer) ObserveBinding(ctx context.Context, agentType, workDir string, panePID int, observedAt time.Time) BindingObservation {
	if ctx == nil {
		ctx = context.Background()
	}
	observedAt = observedAt.UTC()
	observation := BindingObservation{
		AgentType:  canonicalAgentType(agentType, ResumeProvider(agentType)),
		ObservedAt: observedAt,
		Freshness:  BindingUnavailable,
	}
	info := d.DiscoverContext(ctx, agentType, workDir, panePID)
	if info == nil {
		switch ctx.Err() {
		case context.DeadlineExceeded:
			observation.FailureCode = "deadline_exceeded"
		case context.Canceled:
			observation.FailureCode = "cancelled"
		default:
			observation.FailureCode = "not_found"
		}
		return observation
	}

	observation.AgentType = info.AgentType
	observation.SessionID = info.SessionID
	observation.Provider = info.Provider
	observation.Source = info.Source
	observation.SourceUpdatedAt = info.UpdatedAt
	observation.SourcePath = info.SourcePath
	observation.Freshness = BindingFresh
	switch info.Source {
	case DiscoverySourceProcessTree:
		observation.Confidence = 0.99
	case DiscoverySourceCASR:
		observation.Confidence = 0.9
	case DiscoverySourceNativeStore:
		observation.Confidence = 0.75
	default:
		observation.Confidence = 0.5
	}
	if info.Source != DiscoverySourceProcessTree &&
		(info.UpdatedAt.IsZero() || info.UpdatedAt.After(observedAt) || observedAt.Sub(info.UpdatedAt) >= bindingFreshnessHorizon) {
		observation.Freshness = BindingStale
		observation.Confidence *= 0.5
	}
	return observation
}

func sessionClaimKey(provider, sessionID string) string {
	return provider + "\x00" + strings.TrimSpace(sessionID)
}

func (d *Discoverer) claim(info *Info) {
	if info == nil || strings.TrimSpace(info.SessionID) == "" {
		return
	}
	if d.claimedSessions == nil {
		d.claimedSessions = make(map[string]bool)
	}
	d.claimedSessions[sessionClaimKey(info.Provider, info.SessionID)] = true
}

func (d *Discoverer) isClaimed(provider, sessionID string) bool {
	return d.claimedSessions[sessionClaimKey(provider, sessionID)]
}

func (d *Discoverer) discoverCASR(ctx context.Context, agentType, provider, workDir string, processStartedAt int64) *Info {
	cleanWorkDir := filepath.Clean(workDir)
	queryKey := provider + "\x00" + cleanWorkDir
	if d.casrItemsCache == nil {
		d.casrItemsCache = make(map[string][]casrListItem)
	}
	if d.casrChecked == nil {
		d.casrChecked = make(map[string]bool)
	}
	if !d.casrChecked[queryKey] {
		d.casrChecked[queryKey] = true
		lookup := d.lookPath
		if lookup == nil {
			lookup = exec.LookPath
		}
		binary, err := lookup("casr")
		if err == nil {
			runner := d.runCommand
			if runner == nil {
				runner = runDiscoveryCommand
			}
			commandCtx, cancel := context.WithTimeout(ctx, casrDiscoveryTimeout)
			output, runErr := runner(commandCtx, binary,
				"list",
				"--workspace", cleanWorkDir,
				"--provider", provider,
				"--sort", "date",
				"--limit", strconv.Itoa(casrDiscoveryLimit),
				"--json",
			)
			cancel()
			if runErr != nil && ctx.Err() != nil {
				delete(d.casrChecked, queryKey)
				return nil
			}
			if runErr == nil {
				var envelope casrListEnvelope
				if json.Unmarshal(output, &envelope) == nil {
					d.casrItemsCache[queryKey] = envelope.Items
				}
			}
		}
	}
	if ctx.Err() != nil {
		delete(d.casrChecked, queryKey)
		return nil
	}

	var best *casrListItem
	var bestActivity int64
	var bestDelta int64
	for _, item := range d.casrItemsCache[queryKey] {
		if ctx.Err() != nil {
			delete(d.casrChecked, queryKey)
			return nil
		}
		if strings.TrimSpace(item.Provider) != provider || strings.TrimSpace(item.SessionID) == "" {
			continue
		}
		if item.Workspace == "" || !pathWithin(cleanWorkDir, item.Workspace) {
			continue
		}
		if provider == "codex" && codexSessionIsSubagent(item.Path) {
			continue
		}
		if d.isClaimed(provider, item.SessionID) {
			continue
		}
		if processStartedAt > 0 {
			delta, ok := processStartDelta(processStartedAt, item.StartedAt)
			if !ok || (best != nil && delta >= bestDelta) {
				continue
			}
			itemCopy := item
			best = &itemCopy
			bestDelta = delta
			continue
		}
		activity := item.LastActiveAt
		if activity == 0 {
			activity = item.StartedAt
		}
		if best != nil && activity <= bestActivity {
			continue
		}
		itemCopy := item
		best = &itemCopy
		bestActivity = activity
	}
	if best == nil {
		return nil
	}
	info := &Info{
		AgentType:  canonicalAgentType(agentType, provider),
		SessionID:  strings.TrimSpace(best.SessionID),
		Provider:   provider,
		SourcePath: best.Path,
		Source:     DiscoverySourceCASR,
	}
	activity := best.LastActiveAt
	if activity == 0 {
		activity = best.StartedAt
	}
	if activity > 0 {
		info.UpdatedAt = time.UnixMilli(activity)
	}
	return info
}

func processStartDelta(processStartedAt, sessionStartedAt int64) (delta int64, ok bool) {
	if processStartedAt <= 0 || sessionStartedAt <= 0 {
		return 0, false
	}
	if sessionStartedAt < processStartedAt {
		return 0, false
	}
	delta = sessionStartedAt - processStartedAt
	return delta, delta <= processSessionWindow.Milliseconds()
}

func cloneInfo(info *Info) *Info {
	if info == nil {
		return nil
	}
	copy := *info
	return &copy
}

func canonicalAgentType(agentType, provider string) string {
	switch provider {
	case "claude":
		return "cc"
	case "codex":
		return "cod"
	case "gemini":
		return "gmi"
	case "antigravity":
		return "agy"
	case "omp":
		return "omp"
	case "pi":
		return "pi"
	default:
		return strings.ToLower(strings.TrimSpace(agentType))
	}
}

// pathWithin reports whether candidate is root or a real descendant of root.
// filepath.Rel avoids the raw-prefix bug where /repo also matches /repo-other.
func pathWithin(root, candidate string) bool {
	root = filepath.Clean(root)
	candidate = filepath.Clean(candidate)
	rel, err := filepath.Rel(root, candidate)
	if err != nil {
		return false
	}
	return rel == "." || (rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)))
}

func providerCommandMarkers(provider string) []string {
	switch provider {
	case "claude", "codex", "gemini":
		return []string{provider}
	case "antigravity":
		return []string{"agy", "antigravity"}
	case "omp":
		return []string{"omp"}
	case "pi":
		return []string{"pi"}
	default:
		return nil
	}
}

func argvMatchesProvider(provider string, argv []string) bool {
	if provider == "pi" {
		return piExecutableIndex(argv) >= 0
	}
	if provider == "omp" {
		// "omp" is a substring of unrelated commands (compiler, libomp,
		// component): only the exact executable basename identifies it.
		limit := len(argv)
		if limit > 4 {
			limit = 4
		}
		for _, arg := range argv[:limit] {
			if filepath.Base(strings.TrimSpace(arg)) == "omp" {
				return true
			}
		}
		return false
	}
	markers := providerCommandMarkers(provider)
	limit := len(argv)
	if limit > 4 {
		limit = 4
	}
	for _, arg := range argv[:limit] {
		lower := strings.ToLower(arg)
		for _, marker := range markers {
			if strings.Contains(lower, marker) {
				return true
			}
		}
	}
	return false
}

func agentProcessStartMillis(panePID int, provider string) int64 {
	if panePID <= 0 || len(providerCommandMarkers(provider)) == 0 {
		return 0
	}
	type processNode struct {
		pid   int
		depth int
	}
	queue := []processNode{{pid: panePID}}
	seen := map[int]bool{panePID: true}
	for len(queue) > 0 {
		node := queue[0]
		queue = queue[1:]
		if argvMatchesProvider(provider, processutil.GetCmdline(node.pid)) {
			proc, err := gopsprocess.NewProcess(int32(node.pid))
			if err == nil {
				if startedAt, err := proc.CreateTime(); err == nil && startedAt > 0 {
					return startedAt
				}
			}
		}
		if node.depth >= processTreeMaxDepth {
			continue
		}
		for _, child := range processutil.GetChildPIDs(node.pid, processTreeFanout) {
			if child <= 0 || seen[child] || len(seen) >= processTreeMaxNodes {
				continue
			}
			seen[child] = true
			queue = append(queue, processNode{pid: child, depth: node.depth + 1})
		}
	}
	return 0
}

// discoverProcessSession identifies a provider session owned by the pane's
// process tree. Explicit resume argv wins; otherwise open session files are
// inspected in numeric fd order, with Codex subagent thread files excluded.
// Linux uses /proc, macOS uses lsof, and other platforms fall through to
// CASR/native discovery.
// claudeSessionIDPattern is the shape of a Claude Code session id (a UUID); it
// also keeps the id safe to use as a file name.
var claudeSessionIDPattern = regexp.MustCompile(`^[A-Za-z0-9-]{8,128}$`)

// claudeProcessSession binds a running Claude Code process to the session it
// is writing. Claude Code records each interactive process in
// ~/.claude/sessions/<pid>.json with its session id, working directory and
// kernel start time. Requiring that start time to match the live process
// rejects a record left behind by an earlier process with the same PID. Panes
// sharing one directory each resolve to their own session this way, where the
// newest transcript in the directory cannot tell them apart. Where the start
// time cannot be checked (platforms other than Linux and macOS), no binding
// is made.
func claudeProcessSession(agentType, home string, pid int) *Info {
	if home == "" || pid <= 0 {
		return nil
	}
	start, ok := claudeProcessStart(pid)
	if !ok {
		return nil
	}
	file, err := os.Open(filepath.Join(home, ".claude", "sessions", strconv.Itoa(pid)+".json"))
	if err != nil {
		return nil
	}
	defer file.Close()
	var record struct {
		PID       int    `json:"pid"`
		SessionID string `json:"sessionId"`
		Cwd       string `json:"cwd"`
		ProcStart string `json:"procStart"`
	}
	if err := json.NewDecoder(io.LimitReader(file, 64<<10)).Decode(&record); err != nil {
		return nil
	}
	id := strings.TrimSpace(record.SessionID)
	if record.PID != pid || strings.TrimSpace(record.ProcStart) != start || !claudeSessionIDPattern.MatchString(id) {
		return nil
	}
	info := &Info{
		AgentType: canonicalAgentType(agentType, "claude"),
		SessionID: id,
		Provider:  "claude",
		Source:    DiscoverySourceProcessTree,
		processProof: &processSessionProof{
			pid: pid, start: start, sessionID: id,
		},
	}
	if cwd := strings.TrimSpace(record.Cwd); filepath.IsAbs(cwd) {
		path := filepath.Join(home, ".claude", "projects", encodeClaudeProjectDir(cwd), id+".jsonl")
		if st, err := os.Stat(path); err == nil && st.Mode().IsRegular() {
			info.SourcePath, info.UpdatedAt = path, st.ModTime()
			info.processProof.path, info.processProof.file = path, st
		}
	}
	// The PID can exit or be reused while its record and transcript are read.
	// A fresh start-time observation must still identify the same lifetime.
	if current, ok := claudeProcessStart(pid); !ok || current != start {
		return nil
	}
	return info
}

// claudeProcStartLayout is how Claude Code records procStart on macOS: the
// `ps -o lstart=` rendering of the start time in UTC and the C locale, for
// example "Wed Dec  2 04:33:14 2026".
const claudeProcStartLayout = "Mon Jan _2 15:04:05 2006"

// claudeProcessStart returns a live process's start time in the form Claude
// Code writes as procStart: clock ticks since boot on Linux, and on macOS the
// UTC lstart rendering, which has one-second resolution like the record. Before
// macOS was handled here, every Claude pane there went without a session
// binding, so neither `context status` nor rotation had its usage (ntm#410).
func claudeProcessStart(pid int) (string, bool) {
	switch runtime.GOOS {
	case "linux":
		return linuxProcessStartTicks(pid)
	case "darwin":
		if pid <= 0 {
			return "", false
		}
		started, err := processutil.StartTime(pid)
		if err != nil || started.IsZero() {
			return "", false
		}
		return started.UTC().Format(claudeProcStartLayout), true
	default:
		return "", false
	}
}

// linuxProcessStartTicks returns a process's start time in clock ticks since
// boot (field 22 of /proc/<pid>/stat), the value Claude Code records as
// procStart. It reports false off Linux or once the process is gone.
func linuxProcessStartTicks(pid int) (string, bool) {
	if runtime.GOOS != "linux" || pid <= 0 {
		return "", false
	}
	data, err := os.ReadFile("/proc/" + strconv.Itoa(pid) + "/stat")
	if err != nil {
		return "", false
	}
	// The command name (field 2) may contain spaces and parentheses, so the
	// remaining fields are counted from the last ')': index 0 is field 3.
	end := bytes.LastIndexByte(data, ')')
	if end < 0 {
		return "", false
	}
	fields := strings.Fields(string(data[end+1:]))
	if len(fields) < 20 {
		return "", false
	}
	return fields[19], true
}

// DiscoverProcessSession binds a pane to its agent's session through the
// pane's process tree only. Claude requires its own live per-process session
// record: an argv selector can outlive /clear, and an open file may belong to a
// transcript the agent is merely inspecting. Unlike Discoverer.DiscoverContext
// this never falls back to a workspace or open-file heuristic for Claude.
// Multiple Claude roots and ambiguous interpreter invocations are unbound.
func DiscoverProcessSession(ctx context.Context, agentType string, panePID int) *Info {
	provider := ResumeProvider(agentType)
	if ctx == nil || ctx.Err() != nil || provider == "" || panePID <= 0 {
		return nil
	}
	home, _ := os.UserHomeDir()
	info := discoverProcessSessionWithPolicy(ctx, agentType, provider, home, panePID, provider == "claude")
	if ctx.Err() != nil {
		return nil
	}
	// Pi's process-aware discovery can also return a startup-window
	// correlation for best-effort capture. Exact-only consumers, such as
	// per-pane context accounting, must never promote that weaker evidence.
	if info != nil && info.Source == DiscoverySourceNativeStore {
		return nil
	}
	if info != nil && info.Source == "" {
		info.Source = DiscoverySourceProcessTree
	}
	return info
}

func discoverProcessSession(ctx context.Context, agentType, provider, home string, panePID int) *Info {
	return discoverProcessSessionWithPolicy(ctx, agentType, provider, home, panePID, false)
}

// claudeProcessCommand recognizes an actual Claude entry point, not a shell,
// editor or tool whose arguments merely mention Claude. The second result is
// false when an interpreter invocation is ambiguous: traversing that process
// could mistake a main Claude agent's child for the pane's agent.
func claudeProcessCommand(argv []string) (claude, understood bool) {
	if len(argv) == 0 {
		return false, false
	}
	command := strings.TrimSpace(argv[0])
	binary := filepath.Base(command)
	switch binary {
	case "claude", "claude-code":
		return true, true
	case "node", "nodejs", "bun":
	default:
		return strings.HasSuffix(filepath.ToSlash(filepath.Dir(command)), "/claude/versions"), true
	}
	// Only skip explicit, non-executing runtime options. Evaluation, preload,
	// loader and unknown modes can run Claude without naming its entry script,
	// so they must stop strict traversal instead of exposing a child session.
	bunRun := false
	for i := 1; i < len(argv); i++ {
		arg := strings.TrimSpace(argv[i])
		if arg == "--" {
			i++
			if i >= len(argv) {
				return false, false
			}
			arg = strings.TrimSpace(argv[i])
		} else if strings.HasPrefix(arg, "-") {
			option, value, hasValue := strings.Cut(arg, "=")
			switch option {
			case "--no-warnings", "--enable-source-maps", "--trace-warnings", "--no-deprecation":
				if hasValue {
					return false, false
				}
				continue
			case "--smol":
				if binary != "bun" || hasValue {
					return false, false
				}
				continue
			case "--max-old-space-size", "--max-semi-space-size", "--stack-size":
				if binary == "bun" {
					return false, false
				}
			case "--cwd":
				if binary != "bun" {
					return false, false
				}
			default:
				return false, false
			}
			if !hasValue {
				i++
				if i >= len(argv) {
					return false, false
				}
				value = strings.TrimSpace(argv[i])
			}
			if value == "" || strings.HasPrefix(value, "-") {
				return false, false
			}
			continue
		} else if binary == "bun" && arg == "run" && !bunRun {
			bunRun = true
			continue
		}
		// npm's executable symlink may remain in argv after its shebang
		// launches Node. Only this script position can identify Claude;
		// unfamiliar scripts and their arguments cannot prove a safe wrapper.
		matches := filepath.Base(arg) == "claude" || filepath.Base(arg) == "claude-code" ||
			strings.HasSuffix(filepath.ToSlash(arg), "/@anthropic-ai/claude-code/cli.js")
		return matches, matches
	}
	return false, false
}

// Capture/restore may retain best-effort process discovery; automatic usage
// consumers require authoritative Claude session metadata. Both use the same
// bounded traversal, with stricter evidence and ambiguity handling here.
func discoverProcessSessionWithPolicy(ctx context.Context, agentType, provider, home string, panePID int, requireClaudeRecord bool) *Info {
	if ctx == nil || ctx.Err() != nil || (runtime.GOOS != "linux" && runtime.GOOS != "darwin") || panePID <= 0 {
		return nil
	}

	type processNode struct {
		pid   int
		depth int
	}
	queue := []processNode{{pid: panePID}}
	seen := map[int]bool{panePID: true}
	var claudeBinding *Info
	var claudePID int
	for len(queue) > 0 {
		if ctx.Err() != nil {
			return nil
		}
		node := queue[0]
		queue = queue[1:]
		argv := processutil.GetCmdlineContext(ctx, node.pid)
		if requireClaudeRecord {
			if len(argv) == 0 {
				return nil // An unreadable/exited branch cannot prove uniqueness.
			}
			isClaude, understood := claudeProcessCommand(argv)
			if !understood {
				return nil // An unknown interpreter may itself be the main agent.
			}
			if isClaude {
				if claudeBinding != nil {
					return nil // More than one main Claude process under this pane.
				}
				claudeBinding = claudeProcessSession(agentType, home, node.pid)
				if claudeBinding == nil {
					return nil // Never substitute a descendant or an open foreign file.
				}
				claudePID = node.pid
				// Tool-launched Claude children are not the pane's conversation.
				// Continue inspecting siblings, without entering this subtree.
				continue
			}
		} else {
			if provider == "pi" && argvMatchesProvider(provider, argv) {
				return discoverPiProcess(ctx, agentType, home, node.pid, argv)
			}
			// Native metadata follows /clear, unlike an old --resume argument.
			if provider == "claude" && argvMatchesProvider(provider, argv) {
				if info := claudeProcessSession(agentType, home, node.pid); info != nil {
					return info
				}
			}
			if info := processNodeSession(agentType, provider, argv, func() []string {
				return openSessionFiles(ctx, node.pid, provider)
			}); info != nil {
				return info
			}
		}
		if !requireClaudeRecord && node.depth >= processTreeMaxDepth {
			continue
		}
		limit := processTreeFanout
		if requireClaudeRecord {
			limit++ // Observe truncation instead of accepting a partial tree.
		}
		children := processutil.GetChildPIDsContext(ctx, node.pid, limit)
		if requireClaudeRecord && (len(children) > processTreeFanout ||
			(node.depth >= processTreeMaxDepth && len(children) > 0)) {
			return nil
		}
		if node.depth >= processTreeMaxDepth {
			continue
		}
		for _, child := range children {
			if child <= 0 || seen[child] || len(seen) >= processTreeMaxNodes {
				if requireClaudeRecord {
					return nil
				}
				continue
			}
			seen[child] = true
			queue = append(queue, processNode{pid: child, depth: node.depth + 1})
		}
	}
	if claudeBinding != nil {
		// Reject /clear, exit or exec while sibling roots were being checked.
		current := claudeProcessSession(agentType, home, claudePID)
		if current == nil || current.SessionID != claudeBinding.SessionID ||
			current.SourcePath != claudeBinding.SourcePath {
			return nil
		}
		isClaude, _ := claudeProcessCommand(processutil.GetCmdlineContext(ctx, claudePID))
		if !isClaude || ctx.Err() != nil {
			return nil
		}
		return current
	}
	return nil
}

func processNodeSession(agentType, provider string, argv []string, openFiles func() []string) *Info {
	if !argvMatchesProvider(provider, argv) {
		return nil
	}
	if provider == "antigravity" && openFiles != nil {
		// A resumed conversation still needs its open descriptor to identify
		// the store. A process may have both the database and its brain open.
		// Do not arbitrarily pick one if they name different conversations.
		resumed := resumedSessionID(provider, argv)
		var bound *Info
		var boundRoot string
		for _, path := range openFiles() {
			id := antigravitySessionID(path)
			if id == "" {
				continue
			}
			root := filepath.Dir(filepath.Dir(path))
			if (resumed != "" && resumed != id) || (bound != nil && (bound.SessionID != id || boundRoot != root)) {
				return nil
			}
			boundRoot = root
			bound = infoFromSessionFile(agentType, provider, path)
		}
		if bound != nil {
			return bound
		}
		// A resume flag without an open descriptor still identifies the
		// session for resume, but cannot supply transcript evidence.
		if resumed != "" {
			return &Info{AgentType: "agy", Provider: provider, SessionID: resumed}
		}
		return nil
	}
	if provider == "pi" {
		selection, ok := piProcessSelection(argv)
		if !ok {
			return nil
		}
		if selection.selector != "" {
			// Prefixes and relative paths require the process cwd and store.
			if !selection.exact && filepath.IsAbs(selection.selector) {
				return infoFromSessionFile(agentType, provider, selection.selector)
			}
			return nil
		}
	}
	if id := resumedSessionID(provider, argv); id != "" {
		return &Info{
			AgentType: canonicalAgentType(agentType, provider),
			SessionID: id,
			Provider:  provider,
		}
	}
	if openFiles == nil {
		return nil
	}
	for _, path := range openFiles() {
		if provider == "codex" && codexSessionIsSubagent(path) {
			continue
		}
		if info := infoFromSessionFile(agentType, provider, path); info != nil {
			return info
		}
	}
	return nil
}

func resumedSessionID(provider string, argv []string) string {
	var flag string
	switch provider {
	case "claude", "gemini":
		flag = "--resume"
	case "codex":
		flag = "resume"
	case "antigravity":
		flag = "--conversation"
	case "omp":
		if !argvMatchesProvider(provider, argv) {
			return ""
		}
		return ompResumedSessionID(argv)
	case "pi":
		selection, ok := piProcessSelection(argv)
		if !ok || selection.selector == "" {
			return ""
		}
		if selection.exact && piSessionIDPattern.MatchString(selection.selector) {
			return selection.selector
		}
		if filepath.IsAbs(selection.selector) {
			if header, ok := readPiSessionHeader(selection.selector); ok {
				return header.ID
			}
		}
		return ""
	default:
		return ""
	}
	if !argvMatchesProvider(provider, argv) {
		return ""
	}
	for i := 0; i+1 < len(argv); i++ {
		if argv[i] != flag {
			continue
		}
		if provider == "codex" {
			for _, candidate := range argv[i+1:] {
				candidate = strings.TrimSpace(candidate)
				if codexUUIDAtEndPattern.FindString(candidate) == candidate {
					return candidate
				}
			}
			return ""
		}
		candidate := strings.TrimSpace(argv[i+1])
		if candidate == "" || strings.HasPrefix(candidate, "-") {
			return ""
		}
		if provider == "gemini" {
			if strings.EqualFold(candidate, "latest") {
				return ""
			}
			if _, err := strconv.Atoi(candidate); err == nil {
				return ""
			}
		}
		return candidate
	}
	return ""
}

func openSessionFiles(ctx context.Context, pid int, provider string) []string {
	openFiles := processOpenFiles(ctx, pid)
	sort.Slice(openFiles, func(i, j int) bool { return openFiles[i].fd < openFiles[j].fd })

	paths := make([]string, 0, 1)
	for _, openFile := range openFiles {
		if ctx.Err() != nil {
			return nil
		}
		if !filepath.IsAbs(openFile.path) {
			continue
		}
		if isProviderSessionFile(provider, openFile.path) {
			paths = append(paths, openFile.path)
		}
	}
	return paths
}

type processOpenFile struct {
	fd   int
	path string
}

func processOpenFiles(ctx context.Context, pid int) []processOpenFile {
	if ctx == nil || ctx.Err() != nil {
		return nil
	}
	if runtime.GOOS == "darwin" {
		ctx, cancel := context.WithTimeout(ctx, processFilesTimeout)
		defer cancel()
		cmd := exec.CommandContext(ctx, "lsof", "-a", "-p", strconv.Itoa(pid), "-Ffn")
		cmd.WaitDelay = 100 * time.Millisecond
		output, err := cmd.Output()
		if err != nil {
			return nil
		}
		return parseLsofOpenFiles(string(output))
	}
	if runtime.GOOS != "linux" {
		return nil
	}
	entries, err := os.ReadDir(fmt.Sprintf("/proc/%d/fd", pid))
	if err != nil {
		return nil
	}
	files := make([]processOpenFile, 0, len(entries))
	for _, entry := range entries {
		if ctx.Err() != nil {
			return nil
		}
		target, err := os.Readlink(filepath.Join("/proc", strconv.Itoa(pid), "fd", entry.Name()))
		if err != nil {
			continue
		}
		fd, err := strconv.Atoi(entry.Name())
		if err != nil {
			continue
		}
		files = append(files, processOpenFile{fd: fd, path: target})
	}
	return files
}

func parseLsofOpenFiles(output string) []processOpenFile {
	files := make([]processOpenFile, 0)
	currentFD := -1
	for _, line := range strings.Split(output, "\n") {
		if len(line) < 2 {
			continue
		}
		switch line[0] {
		case 'f':
			currentFD = -1
			end := 1
			for end < len(line) && line[end] >= '0' && line[end] <= '9' {
				end++
			}
			if end > 1 {
				currentFD, _ = strconv.Atoi(line[1:end])
			}
		case 'n':
			if currentFD >= 0 {
				files = append(files, processOpenFile{fd: currentFD, path: line[1:]})
			}
		}
	}
	return files
}

func isProviderSessionFile(provider, path string) bool {
	base := filepath.Base(path)
	switch provider {
	case "claude":
		return strings.HasSuffix(base, ".jsonl") &&
			filepath.Base(filepath.Dir(filepath.Dir(path))) == "projects"
	case "codex":
		return strings.HasPrefix(base, "rollout-") && strings.HasSuffix(base, ".jsonl") &&
			hasAncestor(filepath.Dir(path), "sessions", 4)
	case "gemini":
		return filepath.Base(filepath.Dir(path)) == "chats" &&
			strings.HasPrefix(base, "session-") &&
			(strings.HasSuffix(base, ".json") || strings.HasSuffix(base, ".jsonl"))
	case "antigravity":
		return antigravitySessionID(path) != ""
	case "omp":
		// omp holds its main transcript open for append; sub-agent
		// transcripts (<AgentName>.jsonl) are open too but never match.
		return OmpSessionID(path) != ""
	case "pi":
		_, ok := readPiSessionHeader(path)
		return ok
	default:
		return false
	}
}

// Antigravity closes the conversation database between turns but can keep
// the matching brain directory open (#410). Require a whole UUID and the
// native store layout, not a similarly named project file or a WAL sidecar.
func antigravitySessionID(path string) string {
	parent := filepath.Dir(path)
	if !filepath.IsAbs(path) || filepath.Base(filepath.Dir(parent)) != "antigravity-cli" {
		return ""
	}
	id := filepath.Base(path)
	switch filepath.Base(parent) {
	case "conversations":
		var ok bool
		if id, ok = strings.CutSuffix(id, ".db"); !ok {
			return ""
		}
	case "brain":
	default:
		return ""
	}
	if len(id) != 36 || !codexUUIDAtEndPattern.MatchString(id) {
		return ""
	}
	return id
}

// AntigravityTranscriptPath resolves the planner log for an exact process
// binding. A cwd match or an argv-only conversation ID has no bound store.
func AntigravityTranscriptPath(info *Info) string {
	if info == nil || info.Provider != "antigravity" || info.Source != DiscoverySourceProcessTree ||
		info.SessionID == "" || antigravitySessionID(info.SourcePath) != info.SessionID {
		return ""
	}
	root := filepath.Dir(filepath.Dir(info.SourcePath))
	return filepath.Join(root, "brain", info.SessionID, ".system_generated", "logs", "transcript.jsonl")
}

func hasAncestor(path, name string, maxDepth int) bool {
	for depth := 0; depth <= maxDepth; depth++ {
		if filepath.Base(path) == name {
			return true
		}
		parent := filepath.Dir(path)
		if parent == path {
			break
		}
		path = parent
	}
	return false
}

func infoFromSessionFile(agentType, provider, path string) *Info {
	var id string
	switch provider {
	case "claude":
		id = strings.TrimSuffix(filepath.Base(path), ".jsonl")
	case "codex":
		id = codexSessionID(path)
	case "gemini":
		id = geminiSessionID(path)
	case "antigravity":
		id = antigravitySessionID(path)
	case "omp":
		id = OmpSessionID(path)
	case "pi":
		if header, ok := readPiSessionHeader(path); ok {
			id = header.ID
		}
	}
	if id == "" {
		return nil
	}
	info := &Info{
		AgentType:  canonicalAgentType(agentType, provider),
		SessionID:  id,
		Provider:   provider,
		SourcePath: path,
	}
	if stat, err := os.Stat(path); err == nil {
		info.UpdatedAt = stat.ModTime()
	}
	return info
}

// encodeClaudeProjectDir reproduces Claude Code's project-directory encoding:
// every non-alphanumeric character in the absolute cwd becomes '-', e.g.
//
//	/data/projects/ntm                -> -data-projects-ntm
//	/data/projects/mcp_agent_mail     -> -data-projects-mcp-agent-mail
//	/data/projects/jeffreys-skills.md -> -data-projects-jeffreys-skills-md
//
// This must match Claude Code's own encoder exactly (`replace(/[^a-zA-Z0-9]/g,
// "-")`). An earlier revision preserved '_', which made discoverClaude look in a
// non-existent (or, worse, a different project's hyphen-variant) directory and
// resume the wrong session — verified against the real `~/.claude/projects/`
// session dirs, where every underscore cwd maps to a hyphenated directory.
func encodeClaudeProjectDir(workDir string) string {
	cleaned := filepath.Clean(workDir)
	return claudeNonAlnumPattern.ReplaceAllString(cleaned, "-")
}

func discoverClaudeContext(ctx context.Context, home, workDir string) *Info {
	if ctx.Err() != nil {
		return nil
	}
	projDir := filepath.Join(home, ".claude", "projects", encodeClaudeProjectDir(workDir))
	path, mod := newestFileWithExtContext(ctx, projDir, ".jsonl")
	if path == "" {
		return nil
	}
	id := strings.TrimSuffix(filepath.Base(path), ".jsonl")
	if id == "" {
		return nil
	}
	return &Info{
		AgentType:  "cc",
		SessionID:  id,
		Provider:   "claude",
		SourcePath: path,
		UpdatedAt:  mod,
	}
}

func discoverCodexContext(ctx context.Context, home, workDir string, claimed map[string]bool) *Info {
	if ctx.Err() != nil {
		return nil
	}
	root := filepath.Join(home, ".codex", "sessions")
	path, mod := newestCodexRolloutForCwdContext(ctx, root, filepath.Clean(workDir), claimed)
	if path == "" {
		return nil
	}
	id := codexSessionID(path)
	if id == "" {
		return nil
	}
	return &Info{
		AgentType:  "cod",
		SessionID:  id,
		Provider:   "codex",
		SourcePath: path,
		UpdatedAt:  mod,
	}
}

func discoverGeminiContext(ctx context.Context, home, workDir string, processStartedAt int64, claimed map[string]bool) *Info {
	if ctx.Err() != nil {
		return nil
	}
	root := filepath.Join(home, ".gemini", "tmp")
	path, mod := newestGeminiSessionForCwdContext(ctx, root, filepath.Clean(workDir), processStartedAt, claimed)
	if path == "" {
		return nil
	}
	id := geminiSessionID(path)
	if id == "" {
		return nil
	}
	return &Info{
		AgentType:  "gmi",
		SessionID:  id,
		Provider:   "gemini",
		SourcePath: path,
		UpdatedAt:  mod,
	}
}

func discoverAntigravityContext(ctx context.Context, home, workDir string) *Info {
	if ctx.Err() != nil {
		return nil
	}
	root := filepath.Join(home, ".gemini", "antigravity-cli", "conversations")
	path, mod := newestAntigravityConversationForCwdContext(ctx, root, filepath.Clean(workDir))
	if path == "" {
		return nil
	}
	id := strings.TrimSuffix(filepath.Base(path), ".db")
	if id == "" {
		return nil
	}
	return &Info{
		AgentType:  "agy",
		SessionID:  id,
		Provider:   "antigravity",
		SourcePath: path,
		UpdatedAt:  mod,
	}
}

// ompTranscriptNamePattern matches an Oh My Pi main transcript name,
// <ISO-timestamp>_<uuid>.jsonl (omp v18.2.3:
// 2026-09-17T05-08-51-899Z_01a0adc4-823b-70d0-aa1d-80adef4fd1b1.jsonl).
// Sub-agent transcripts (<timestamp>_<uuid>/<AgentName>.jsonl) never match.
var ompTranscriptNamePattern = regexp.MustCompile(`^\d{4}-\d{2}-\d{2}T[0-9-]+Z_([0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12})\.jsonl$`)

// ompSessionProbeLimit bounds how many of a store directory's newest-named
// transcripts are stat'ed. Names sort by creation time, so a live pane's
// session is among the newest without statting a project's whole history.
const ompSessionProbeLimit = 8

// OmpSessionID returns the session id (the uuid `omp --resume` accepts) of an
// omp main transcript path, or "" for any other path.
func OmpSessionID(path string) string {
	m := ompTranscriptNamePattern.FindStringSubmatch(filepath.Base(path))
	if m == nil {
		return ""
	}
	return m[1]
}

// OmpSessionRoots returns the omp session stores a pane launched with this
// environment can write to, most specific first, following omp v18's
// directory resolver: PI_CODING_AGENT_SESSION_DIR; then, for the default
// profile, PI_CODING_AGENT_DIR/sessions, <home>/<PI_CONFIG_DIR|.omp>/agent/
// sessions and $XDG_DATA_HOME/omp/sessions; for a named profile (OMP_PROFILE,
// legacy PI_PROFILE) the profile's agent/sessions and XDG profile sessions.
// Missing directories are tolerated by the scanners.
func OmpSessionRoots(home string, getenv func(string) string) []string {
	env := func(key string) string {
		if getenv == nil {
			return ""
		}
		return strings.TrimSpace(getenv(key))
	}
	var roots []string
	if dir := env("PI_CODING_AGENT_SESSION_DIR"); dir != "" {
		roots = append(roots, dir)
	}
	profile := env("OMP_PROFILE")
	if profile == "" {
		profile = env("PI_PROFILE")
	}
	if profile == "default" {
		profile = ""
	}
	cfgName := strings.TrimLeft(env("PI_CONFIG_DIR"), `/\`)
	if cfgName == "" {
		cfgName = ".omp"
	}
	xdg := env("XDG_DATA_HOME")
	if profile == "" {
		if dir := env("PI_CODING_AGENT_DIR"); dir != "" {
			roots = append(roots, filepath.Join(dir, "sessions"))
		}
		if home != "" {
			roots = append(roots, filepath.Join(home, cfgName, "agent", "sessions"))
		}
		if xdg != "" {
			roots = append(roots, filepath.Join(xdg, "omp", "sessions"))
		}
		return roots
	}
	if home != "" {
		roots = append(roots, filepath.Join(home, cfgName, "profiles", profile, "agent", "sessions"))
	}
	if xdg != "" {
		roots = append(roots, filepath.Join(xdg, "omp", "profiles", profile, "sessions"))
	}
	return roots
}

// ompResumedSessionID extracts the session an omp process was resumed into:
// `--resume <id|prefix|path>`, `-r <…>`, or `--resume=<…>`. A transcript path
// resolves to its id; a bare --resume (omp's interactive picker) yields "".
func ompResumedSessionID(argv []string) string {
	for i, arg := range argv {
		var candidate string
		switch {
		case strings.HasPrefix(arg, "--resume="):
			candidate = strings.TrimPrefix(arg, "--resume=")
		case arg == "--resume" || arg == "-r":
			if i+1 < len(argv) {
				candidate = argv[i+1]
			}
		default:
			continue
		}
		candidate = strings.TrimSpace(candidate)
		if candidate == "" || strings.HasPrefix(candidate, "-") {
			return ""
		}
		if id := OmpSessionID(candidate); id != "" {
			return id
		}
		return candidate
	}
	return ""
}

// NewestOmpTranscriptForCwd locates the omp main transcript most likely
// belonging to a pane working in workDir. Each store holds one <safe-path>
// directory per working directory (PI_CODING_AGENT_SESSION_DIR may also hold
// flat files), so each directory is gated by the session-header cwd of its
// newest-named transcript instead of re-deriving omp's path encoding. Within
// matching directories, unclaimed transcripts compete by mtime: the newest
// modified after newerThan wins, else the newest overall.
func NewestOmpTranscriptForCwd(roots []string, workDir string, newerThan time.Time, claimed map[string]bool) (string, time.Time) {
	if workDir == "" {
		return "", time.Time{}
	}
	workDir = filepath.Clean(workDir)
	var newest, newestFresh string
	var newestT, newestFreshT time.Time
	seen := make(map[string]bool)
	consider := func(dir string) {
		dir = filepath.Clean(dir)
		if seen[dir] {
			return
		}
		seen[dir] = true
		entries, err := os.ReadDir(dir)
		if err != nil {
			return
		}
		names := make([]string, 0, len(entries))
		for _, e := range entries {
			if !e.IsDir() && ompTranscriptNamePattern.MatchString(e.Name()) {
				names = append(names, e.Name())
			}
		}
		if len(names) == 0 {
			return
		}
		sort.Sort(sort.Reverse(sort.StringSlice(names)))
		if len(names) > ompSessionProbeLimit {
			names = names[:ompSessionProbeLimit]
		}
		if cwd, ok := ompTranscriptCwd(filepath.Join(dir, names[0])); !ok || cwd != workDir {
			return
		}
		for _, name := range names {
			path := filepath.Join(dir, name)
			if claimed[sessionClaimKey("omp", OmpSessionID(path))] {
				continue
			}
			info, err := os.Stat(path)
			if err != nil {
				continue
			}
			mt := info.ModTime()
			if mt.After(newestT) {
				newest, newestT = path, mt
			}
			if mt.After(newerThan) && mt.After(newestFreshT) {
				newestFresh, newestFreshT = path, mt
			}
		}
	}
	for _, root := range roots {
		if root == "" {
			continue
		}
		consider(root)
		entries, err := os.ReadDir(root)
		if err != nil {
			continue
		}
		for _, e := range entries {
			if e.IsDir() {
				consider(filepath.Join(root, e.Name()))
			}
		}
	}
	if newestFresh != "" {
		return newestFresh, newestFreshT
	}
	return newest, newestT
}

// ompTranscriptCwd reads the cwd recorded by an omp transcript's "session"
// header. The header follows a space-padded "title" line (omp rewrites the
// title in place), so a bounded head is scanned line by line.
func ompTranscriptCwd(path string) (string, bool) {
	file, err := os.Open(path)
	if err != nil {
		return "", false
	}
	defer file.Close()
	head := make([]byte, 64*1024)
	n, _ := io.ReadFull(file, head)
	for _, line := range bytes.Split(head[:n], []byte("\n")) {
		if !bytes.Contains(line, []byte(`"session"`)) {
			continue
		}
		var header struct {
			Type string `json:"type"`
			Cwd  string `json:"cwd"`
		}
		if err := json.Unmarshal(bytes.TrimSpace(line), &header); err != nil || header.Type != "session" {
			continue
		}
		if header.Cwd == "" {
			return "", false
		}
		return filepath.Clean(header.Cwd), true
	}
	return "", false
}

func discoverOmpContext(ctx context.Context, home, workDir string, claimed map[string]bool) *Info {
	if ctx.Err() != nil {
		return nil
	}
	path, mod := NewestOmpTranscriptForCwd(OmpSessionRoots(home, os.Getenv), workDir, time.Time{}, claimed)
	if path == "" || ctx.Err() != nil {
		return nil
	}
	return &Info{
		AgentType:  "omp",
		SessionID:  OmpSessionID(path),
		Provider:   "omp",
		SourcePath: path,
		UpdatedAt:  mod,
	}
}

func newestFileWithExtContext(ctx context.Context, dir, ext string) (string, time.Time) {
	if ctx.Err() != nil {
		return "", time.Time{}
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		return "", time.Time{}
	}
	var bestPath string
	var bestMod time.Time
	for _, e := range entries {
		if ctx.Err() != nil {
			return "", time.Time{}
		}
		if e.IsDir() || !strings.HasSuffix(e.Name(), ext) {
			continue
		}
		info, err := e.Info()
		if err != nil {
			continue
		}
		if bestPath == "" || info.ModTime().After(bestMod) {
			bestPath = filepath.Join(dir, e.Name())
			bestMod = info.ModTime()
		}
	}
	return bestPath, bestMod
}

func newestCodexRolloutForCwdContext(ctx context.Context, root, workDir string, claimed map[string]bool) (string, time.Time) {
	var bestPath string
	var bestMod time.Time
	_ = filepath.WalkDir(root, func(path string, d os.DirEntry, err error) error {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if err != nil || d.IsDir() {
			return nil //nolint:nilerr // best-effort scan
		}
		name := d.Name()
		if !strings.HasPrefix(name, "rollout-") || !strings.HasSuffix(name, ".jsonl") {
			return nil
		}
		info, err := d.Info()
		if err != nil {
			return nil //nolint:nilerr
		}
		if bestPath != "" && !info.ModTime().After(bestMod) {
			return nil
		}
		meta, ok := readCodexSessionMeta(path)
		if !ok || codexMetaIsSubagent(meta) {
			return nil
		}
		if claimed[sessionClaimKey("codex", codexMetaID(meta))] {
			return nil
		}
		if workspace := codexMetaWorkspace(meta); workspace == "" || !pathWithin(workDir, workspace) {
			return nil
		}
		bestPath = path
		bestMod = info.ModTime()
		return nil
	})
	if ctx.Err() != nil {
		return "", time.Time{}
	}
	return bestPath, bestMod
}

type codexSessionMeta struct {
	Type    string `json:"type"`
	ID      string `json:"id"`
	Cwd     string `json:"cwd"`
	Payload struct {
		ID           string `json:"id"`
		Cwd          string `json:"cwd"`
		ThreadSource string `json:"thread_source"`
	} `json:"payload"`
}

func readCodexSessionMeta(path string) (codexSessionMeta, bool) {
	file, err := os.Open(path)
	if err != nil {
		return codexSessionMeta{}, false
	}
	defer file.Close()
	var meta codexSessionMeta
	if err := json.NewDecoder(file).Decode(&meta); err != nil || meta.Type != "session_meta" {
		return codexSessionMeta{}, false
	}
	return meta, true
}

func codexMetaWorkspace(meta codexSessionMeta) string {
	if meta.Payload.Cwd != "" {
		return filepath.Clean(meta.Payload.Cwd)
	}
	if meta.Cwd != "" {
		return filepath.Clean(meta.Cwd)
	}
	return ""
}

func codexSessionIsSubagent(path string) bool {
	meta, ok := readCodexSessionMeta(path)
	return ok && codexMetaIsSubagent(meta)
}

func codexMetaIsSubagent(meta codexSessionMeta) bool {
	return strings.EqualFold(strings.TrimSpace(meta.Payload.ThreadSource), "subagent")
}

// codexSessionID reads the provider-native UUID from session_meta. Modern
// rollout filenames also contain a timestamp, so stripping only "rollout-"
// produces an id that `codex resume` rejects.
func codexSessionID(path string) string {
	if meta, ok := readCodexSessionMeta(path); ok {
		if id := codexMetaID(meta); id != "" {
			return id
		}
	}
	base := strings.TrimSuffix(filepath.Base(path), ".jsonl")
	if id := codexUUIDAtEndPattern.FindString(base); id != "" {
		return id
	}
	return strings.TrimPrefix(base, "rollout-")
}

func codexMetaID(meta codexSessionMeta) string {
	if id := strings.TrimSpace(meta.Payload.ID); id != "" {
		return id
	}
	return strings.TrimSpace(meta.ID)
}

func geminiProjectHash(workDir string) string {
	sum := sha256.Sum256([]byte(filepath.Clean(workDir)))
	return fmt.Sprintf("%x", sum)
}

type geminiSessionHeader struct {
	SessionID string `json:"sessionId"`
	StartTime string `json:"startTime"`
}

func readGeminiSessionHeader(path string) (geminiSessionHeader, bool) {
	file, err := os.Open(path)
	if err != nil {
		return geminiSessionHeader{}, false
	}
	defer file.Close()
	var header geminiSessionHeader
	if json.NewDecoder(file).Decode(&header) != nil {
		return geminiSessionHeader{}, false
	}
	return header, true
}

func geminiSessionID(path string) string {
	if header, ok := readGeminiSessionHeader(path); ok && strings.TrimSpace(header.SessionID) != "" {
		return strings.TrimSpace(header.SessionID)
	}
	base := strings.TrimSuffix(filepath.Base(path), filepath.Ext(path))
	return strings.TrimPrefix(base, "session-")
}

func geminiSessionStartedAtMillis(path string) int64 {
	header, ok := readGeminiSessionHeader(path)
	if !ok || strings.TrimSpace(header.StartTime) == "" {
		return 0
	}
	startedAt, err := time.Parse(time.RFC3339Nano, strings.TrimSpace(header.StartTime))
	if err != nil {
		return 0
	}
	return startedAt.UnixMilli()
}

func geminiWorkspaceChatDirsContext(ctx context.Context, root, workDir string) []string {
	if ctx.Err() != nil {
		return nil
	}
	var registry struct {
		Projects map[string]string `json:"projects"`
	}
	if data, err := os.ReadFile(filepath.Join(filepath.Dir(root), "projects.json")); err == nil {
		if json.Unmarshal(data, &registry) != nil {
			registry.Projects = nil
		}
	}
	if ctx.Err() != nil {
		return nil
	}

	dirs := make([]string, 0, 2)
	if slug := strings.TrimSpace(registry.Projects[filepath.Clean(workDir)]); slug != "" {
		candidate := filepath.Join(root, slug, "chats")
		if pathWithin(root, candidate) {
			dirs = append(dirs, candidate)
		}
	}
	legacy := filepath.Join(root, geminiProjectHash(workDir), "chats")
	if len(dirs) == 0 || filepath.Clean(dirs[0]) != filepath.Clean(legacy) {
		dirs = append(dirs, legacy)
	}
	return dirs
}

func newestGeminiSessionForCwdContext(ctx context.Context, root, workDir string, processStartedAt int64, claimed map[string]bool) (string, time.Time) {
	var bestPath string
	var bestMod time.Time
	var bestDelta int64
	for _, chatsDir := range geminiWorkspaceChatDirsContext(ctx, root, workDir) {
		if ctx.Err() != nil {
			return "", time.Time{}
		}
		entries, err := os.ReadDir(chatsDir)
		if err != nil {
			continue
		}
		for _, entry := range entries {
			if ctx.Err() != nil {
				return "", time.Time{}
			}
			if entry.IsDir() {
				continue
			}
			name := entry.Name()
			if !strings.HasPrefix(name, "session-") ||
				(!strings.HasSuffix(name, ".json") && !strings.HasSuffix(name, ".jsonl")) {
				continue
			}
			info, err := entry.Info()
			if err != nil {
				continue
			}
			path := filepath.Join(chatsDir, name)
			if claimed[sessionClaimKey("gemini", geminiSessionID(path))] {
				continue
			}
			if processStartedAt > 0 {
				delta, ok := processStartDelta(processStartedAt, geminiSessionStartedAtMillis(path))
				if !ok || (bestPath != "" && delta >= bestDelta) {
					continue
				}
				bestPath = path
				bestMod = info.ModTime()
				bestDelta = delta
				continue
			}
			if bestPath != "" && !info.ModTime().After(bestMod) {
				continue
			}
			bestPath = path
			bestMod = info.ModTime()
		}
	}
	return bestPath, bestMod
}

func newestAntigravityConversationForCwdContext(ctx context.Context, root, workDir string) (string, time.Time) {
	if ctx.Err() != nil {
		return "", time.Time{}
	}
	entries, err := os.ReadDir(root)
	if err != nil {
		return "", time.Time{}
	}
	var bestPath string
	var bestMod time.Time
	for _, e := range entries {
		if ctx.Err() != nil {
			return "", time.Time{}
		}
		if e.IsDir() || !strings.HasSuffix(e.Name(), ".db") {
			continue
		}
		info, err := e.Info()
		if err != nil {
			continue
		}
		if bestPath != "" && !info.ModTime().After(bestMod) {
			continue
		}
		path := filepath.Join(root, e.Name())
		if !fileContainsCwdContext(ctx, path, workDir) {
			continue
		}
		bestPath = path
		bestMod = info.ModTime()
	}
	return bestPath, bestMod
}

func fileContainsCwdContext(ctx context.Context, path, workDir string) bool {
	if ctx.Err() != nil || workDir == "" {
		return false
	}
	file, err := os.Open(path)
	if err != nil {
		return false
	}
	defer file.Close()

	needle := []byte(workDir)
	buffer := make([]byte, 64*1024)
	carry := make([]byte, 0, len(needle)-1)
	for {
		if ctx.Err() != nil {
			return false
		}
		read, readErr := file.Read(buffer)
		if read > 0 {
			window := make([]byte, 0, len(carry)+read)
			window = append(window, carry...)
			window = append(window, buffer[:read]...)
			if bytes.Contains(window, needle) {
				return true
			}
			keep := len(needle) - 1
			if keep > len(window) {
				keep = len(window)
			}
			carry = append(carry[:0], window[len(window)-keep:]...)
		}
		if readErr != nil {
			return false
		}
	}
}

// Pi's transcript header, not its timestamped filename or encoded directory,
// owns session identity. Custom stores can contain several working directories,
// and old sessions can be resumed after hundreds of newer ones were created.
var piSessionIDPattern = regexp.MustCompile(`^[A-Za-z0-9](?:[A-Za-z0-9._-]*[A-Za-z0-9])?$`)

const piSessionHeaderLimit = 1024 * 1024

type piSessionHeader struct {
	Type      string `json:"type"`
	ID        string `json:"id"`
	Cwd       string `json:"cwd"`
	Timestamp string `json:"timestamp"`
}

func readPiSessionHeader(path string) (piSessionHeader, bool) {
	var header piSessionHeader
	if !strings.HasSuffix(path, ".jsonl") {
		return header, false
	}
	st, err := os.Lstat(path)
	if err != nil || !st.Mode().IsRegular() {
		return header, false
	}
	file, err := os.Open(path)
	if err != nil {
		return header, false
	}
	defer file.Close()
	opened, err := file.Stat()
	if err != nil || !opened.Mode().IsRegular() || !os.SameFile(st, opened) {
		return header, false
	}
	reader := bufio.NewReader(io.LimitReader(file, piSessionHeaderLimit+1))
	scanned := 0
	for {
		line, err := reader.ReadBytes('\n')
		scanned += len(line)
		if scanned > piSessionHeaderLimit || (err != nil && err != io.EOF) {
			return header, false
		}
		line = bytes.TrimSpace(line)
		if len(line) == 0 && err == nil {
			continue
		}
		if json.Unmarshal(line, &header) != nil || header.Type != "session" ||
			!piSessionIDPattern.MatchString(header.ID) || !filepath.IsAbs(header.Cwd) {
			return piSessionHeader{}, false
		}
		header.Cwd = filepath.Clean(header.Cwd)
		return header, true
	}
}

func piResolvePath(home, cwd, path string) string {
	if path == "" {
		return ""
	}
	switch {
	case path == "~":
		if home == "" {
			return ""
		}
		path = home
	case strings.HasPrefix(path, "~/"):
		if home == "" {
			return ""
		}
		path = filepath.Join(home, strings.TrimPrefix(path, "~/"))
	}
	if !filepath.IsAbs(path) {
		if !filepath.IsAbs(cwd) {
			return ""
		}
		path = filepath.Join(cwd, path)
	}
	return filepath.Clean(path)
}

// An explicit store overrides the default, as it does in pi itself. Searching
// both could silently bind a default-store session when the selected store is
// absent, empty or contains a malformed transcript.
func piSessionRoots(home, cwd string, getenv func(string) string, sessionDir string) []string {
	if getenv == nil {
		getenv = func(string) string { return "" }
	}
	if sessionDir == "" {
		sessionDir = getenv("PI_CODING_AGENT_SESSION_DIR")
	}
	if sessionDir != "" {
		if path := piResolvePath(home, cwd, sessionDir); path != "" {
			return []string{path}
		}
		return nil
	}
	agentDir := getenv("PI_CODING_AGENT_DIR")
	if agentDir == "" && home != "" {
		agentDir = filepath.Join(home, ".pi", "agent")
	}
	if path := piResolvePath(home, cwd, agentDir); path != "" {
		return []string{filepath.Join(path, "sessions")}
	}
	return nil
}

// visitPiSessions reads only the root and its direct project directories.
// Header reads are bounded, directory batches check cancellation, and neither
// symlink traversal nor transcript-body parsing is needed for discovery.
func visitPiSessions(ctx context.Context, roots []string, visit func(piSessionHeader, *Info)) {
	visitPiSessionsSince(ctx, roots, time.Time{}, visit)
}

func visitPiSessionsSince(ctx context.Context, roots []string, newerThan time.Time, visit func(piSessionHeader, *Info)) {
	seen := make(map[string]bool)
	var scan func(string, bool)
	scan = func(dir string, projects bool) {
		if ctx.Err() != nil || seen[dir] {
			return
		}
		seen[dir] = true
		file, err := os.Open(dir)
		if err != nil {
			return
		}
		defer file.Close()
		for {
			entries, err := file.ReadDir(128)
			for _, entry := range entries {
				if ctx.Err() != nil {
					return
				}
				path := filepath.Join(dir, entry.Name())
				if projects && entry.IsDir() {
					scan(path, false)
					continue
				}
				if entry.Type()&os.ModeSymlink != 0 || entry.IsDir() || !strings.HasSuffix(entry.Name(), ".jsonl") {
					continue
				}
				st, statErr := entry.Info()
				if statErr != nil || !st.Mode().IsRegular() {
					continue
				}
				if !newerThan.IsZero() && st.ModTime().Before(newerThan) {
					continue
				}
				header, ok := readPiSessionHeader(path)
				if !ok || ctx.Err() != nil {
					continue
				}
				visit(header, &Info{
					AgentType: "pi", Provider: "pi", SessionID: header.ID,
					SourcePath: path, UpdatedAt: st.ModTime(), Source: DiscoverySourceNativeStore,
				})
			}
			if err != nil {
				return
			}
		}
	}
	for _, root := range roots {
		if root != "" {
			scan(filepath.Clean(root), true)
		}
	}
}

// PiSessionRoots returns the Pi session roots for the given home/cwd/env.
func PiSessionRoots(home, cwd string, getenv func(string) string, sessionDir string) []string {
	return piSessionRoots(home, cwd, getenv, sessionDir)
}

// NewestPiTranscriptForCwd locates the newest Pi JSONL transcript matching cwd
// with mtime at or after newerThan, skipping already-claimed sessions.
func NewestPiTranscriptForCwd(roots []string, cwd string, newerThan time.Time, claimed map[string]bool) (string, time.Time) {
	if !filepath.IsAbs(cwd) {
		return "", time.Time{}
	}
	cwd = filepath.Clean(cwd)
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	var newestPath string
	var newestMod time.Time
	visitPiSessionsSince(ctx, roots, newerThan, func(header piSessionHeader, info *Info) {
		if header.Cwd != cwd || claimed[sessionClaimKey("pi", header.ID)] {
			return
		}
		if newestPath == "" || info.UpdatedAt.After(newestMod) ||
			(info.UpdatedAt.Equal(newestMod) && info.SourcePath < newestPath) {
			newestPath = info.SourcePath
			newestMod = info.UpdatedAt
		}
	})
	if ctx.Err() != nil {
		return "", time.Time{}
	}
	return newestPath, newestMod
}

func newestPiSession(ctx context.Context, roots []string, cwd string, claimed map[string]bool) *Info {
	if !filepath.IsAbs(cwd) {
		return nil
	}
	cwd = filepath.Clean(cwd)
	var newest *Info
	visitPiSessions(ctx, roots, func(header piSessionHeader, info *Info) {
		if header.Cwd != cwd || claimed[sessionClaimKey("pi", header.ID)] {
			return
		}
		if newest == nil || info.UpdatedAt.After(newest.UpdatedAt) ||
			(info.UpdatedAt.Equal(newest.UpdatedAt) && info.SourcePath < newest.SourcePath) {
			newest = info
		}
	})
	if ctx.Err() != nil {
		return nil
	}
	return newest
}

func piExecutableIndex(argv []string) int {
	if len(argv) == 0 {
		return -1
	}
	if filepath.Base(argv[0]) == "pi" {
		return 0
	}
	if len(argv) < 2 {
		return -1
	}
	switch filepath.Base(argv[0]) {
	case "node", "nodejs", "bun":
		path := filepath.ToSlash(argv[1])
		if filepath.Base(path) == "pi" ||
			strings.HasSuffix(path, "/@mariozechner/pi-coding-agent/dist/cli.js") ||
			strings.HasSuffix(path, "/@earendil-works/pi-coding-agent/dist/cli.js") ||
			strings.HasSuffix(path, "/@mariozechner/pi-coding-agent/dist/bundle/cli.js") ||
			strings.HasSuffix(path, "/@earendil-works/pi-coding-agent/dist/bundle/cli.js") {
			return 1
		}
	}
	return -1
}

type piSelection struct {
	selector   string
	exact      bool
	sessionDir string
	picker     bool
}

// Parse option boundaries rather than searching for flag-shaped prompt text.
// Unknown separated options cannot prove their arity, so they fail closed.
func piProcessSelection(argv []string) (piSelection, bool) {
	var selection piSelection
	executable := piExecutableIndex(argv)
	if executable < 0 {
		return selection, false
	}
	modeSeen := false
	for i := executable + 1; i < len(argv); i++ {
		flag, value, inline := strings.Cut(argv[i], "=")
		if flag == "--" {
			break
		}
		if !strings.HasPrefix(flag, "-") {
			continue // Initial messages do not establish session identity.
		}
		switch flag {
		case "--session", "--session-id", "--session-dir":
			if !inline {
				if i+1 == len(argv) {
					return selection, false
				}
				i++
				value = argv[i]
			}
			if value == "" || strings.HasPrefix(value, "-") {
				return selection, false
			}
			if flag == "--session-dir" {
				if selection.sessionDir != "" {
					return selection, false
				}
				selection.sessionDir = value
			} else {
				if selection.selector != "" || modeSeen {
					return selection, false
				}
				selection.selector, selection.exact = value, flag == "--session-id"
				if selection.exact && !piSessionIDPattern.MatchString(value) {
					return selection, false
				}
			}
		case "--resume", "-r", "--continue", "-c":
			if inline || modeSeen || selection.selector != "" {
				return selection, false
			}
			modeSeen, selection.picker = true, true
		default:
			switch resumeOption("pi", flag) {
			case resumeForbidden:
				return selection, false
			case resumeBoolean:
				if inline {
					return selection, false
				}
			case resumeValue:
				if !inline {
					if i+1 == len(argv) {
						return selection, false
					}
					i++
				}
			case resumeUnknown:
				if !inline || value == "" {
					return selection, false
				}
			}
		}
	}
	return selection, true
}

func resolvePiSelector(ctx context.Context, roots []string, home, cwd string, selection piSelection) *Info {
	if selection.selector == "" || ctx.Err() != nil {
		return nil
	}
	if !selection.exact && (strings.ContainsAny(selection.selector, `/\`) || strings.HasSuffix(selection.selector, ".jsonl")) {
		path := piResolvePath(home, cwd, selection.selector)
		header, ok := readPiSessionHeader(path)
		// Pi can run a session from another workspace without changing its
		// process cwd. NTM cannot replay that binding using the saved pane
		// directory, so do not present it as a fresh restorable identity.
		if !ok || header.Cwd != filepath.Clean(cwd) || ctx.Err() != nil {
			return nil
		}
		st, err := os.Stat(path)
		if err != nil || !st.Mode().IsRegular() {
			return nil
		}
		return &Info{AgentType: "pi", Provider: "pi", SessionID: header.ID, SourcePath: path, UpdatedAt: st.ModTime()}
	}
	if !piSessionIDPattern.MatchString(selection.selector) {
		return nil
	}
	var exact, prefix *Info
	exactCount, prefixCount := 0, 0
	visitPiSessions(ctx, roots, func(header piSessionHeader, info *Info) {
		if header.Cwd != filepath.Clean(cwd) {
			return
		}
		if header.ID == selection.selector {
			exact, exactCount = info, exactCount+1
		} else if !selection.exact && strings.HasPrefix(header.ID, selection.selector) {
			prefix, prefixCount = info, prefixCount+1
		}
	})
	if ctx.Err() != nil || exactCount > 1 {
		return nil
	}
	if exactCount == 1 {
		return exact
	}
	if prefixCount == 1 {
		return prefix
	}
	return nil
}

func discoverPiProcess(ctx context.Context, agentType, home string, pid int, argv []string) *Info {
	selection, ok := piProcessSelection(argv)
	if !ok {
		return nil
	}
	proc, err := gopsprocess.NewProcess(int32(pid))
	if err != nil {
		return nil
	}
	cwd, err := proc.CwdWithContext(ctx)
	if err != nil || !filepath.IsAbs(cwd) {
		return nil
	}
	environment, err := proc.EnvironWithContext(ctx)
	if err != nil {
		return nil
	}
	env := make(map[string]string)
	for _, assignment := range environment {
		name, value, ok := strings.Cut(assignment, "=")
		if ok && (name == "HOME" || name == "PI_CODING_AGENT_DIR" || name == "PI_CODING_AGENT_SESSION_DIR") {
			env[name] = value
		}
	}
	if env["HOME"] != "" {
		home = env["HOME"]
	}
	roots := piSessionRoots(home, cwd, func(name string) string { return env[name] }, selection.sessionDir)
	if selection.selector != "" {
		info := resolvePiSelector(ctx, roots, home, cwd, selection)
		if info != nil {
			info.AgentType, info.Source = canonicalAgentType(agentType, "pi"), DiscoverySourceProcessTree
		}
		return info
	}
	var opened *Info
	for _, path := range openSessionFiles(ctx, pid, "pi") {
		header, ok := readPiSessionHeader(path)
		if !ok || header.Cwd != filepath.Clean(cwd) {
			continue
		}
		info := infoFromSessionFile(agentType, "pi", path)
		if info == nil {
			continue
		}
		if opened != nil && opened.SourcePath != info.SourcePath {
			return nil
		}
		opened = info
	}
	if opened != nil || selection.picker || ctx.Err() != nil {
		return opened
	}
	started, err := proc.CreateTimeWithContext(ctx)
	if err != nil {
		return nil
	}
	return piSessionNearProcessStart(ctx, roots, cwd, started)
}

// A fresh process normally closes its transcript between appends. A single
// header created in its startup window is weaker native-store evidence, never
// the exact proof supplied by an explicit selector or file descriptor.
func piSessionNearProcessStart(ctx context.Context, roots []string, cwd string, started int64) *Info {
	var candidate *Info
	matches := 0
	visitPiSessions(ctx, roots, func(header piSessionHeader, info *Info) {
		if header.Cwd != filepath.Clean(cwd) {
			return
		}
		created, err := time.Parse(time.RFC3339Nano, header.Timestamp)
		if err != nil {
			return
		}
		if _, ok := processStartDelta(started, created.UnixMilli()); ok {
			candidate, matches = info, matches+1
		}
	})
	if ctx.Err() != nil || matches != 1 {
		return nil
	}
	return candidate
}
