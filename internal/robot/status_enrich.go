package robot

import (
	"context"
	"errors"
	"fmt"
	"math"
	"os"
	"os/exec"
	"regexp"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	gopsprocess "github.com/shirou/gopsutil/v4/process"

	"github.com/Dicklesworthstone/ntm/internal/agent"
	ntmctx "github.com/Dicklesworthstone/ntm/internal/context"
	"github.com/Dicklesworthstone/ntm/internal/process"
	"github.com/Dicklesworthstone/ntm/internal/ratelimit"
	"github.com/Dicklesworthstone/ntm/internal/state"
	"github.com/Dicklesworthstone/ntm/internal/status"
	"github.com/Dicklesworthstone/ntm/internal/tmux"
	"github.com/Dicklesworthstone/ntm/internal/tokens"
	"github.com/Dicklesworthstone/ntm/internal/util"
)

// Output tracking state
var (
	outputStateMu sync.RWMutex
	paneStates    = make(map[string]*paneState)
)

type paneState struct {
	lastHash      string
	lastTS        time.Time
	lastLineCount int
}

// Rate limit patterns
var rateLimitPatterns = []*regexp.Regexp{
	regexp.MustCompile(`(?i)you've hit your limit`),
	regexp.MustCompile(`(?i)rate limit`),
	regexp.MustCompile(`(?i)too many requests`),
	regexp.MustCompile(`RESOURCE_EXHAUSTED`),
	regexp.MustCompile(`resets \d+[ap]m`),
	// Provider usage-limit banners ("hit your usage limit", "plan limit
	// reached", quota exhaustion) are NOT duplicated here: detectRateLimit
	// falls through to ratelimit.DetectRateLimitForAgent, whose canonical
	// usageLimitBannerPatterns vocabulary covers them for every agent type
	// (bd-wtm0w). Add new banner phrasings there, once.
}

var codexRateLimitPatterns = []*regexp.Regexp{
	regexp.MustCompile(`(?i)openai.*rate.?limit`),
	regexp.MustCompile(`(?i)codex.*rate.?limit`),
	regexp.MustCompile(`(?i)insufficient_quota`),
	regexp.MustCompile(`(?i)billing.*limit|limit.*billing`),
	regexp.MustCompile(`(?i)usage.*(?:cap|limit).*reached`),
	regexp.MustCompile(`(?i)tokens?\s+per\s+min`),
	regexp.MustCompile(`(?i)requests?\s+per\s+min`),
	regexp.MustCompile(`(?i)RateLimitError`),
}

func enrichAgentStatus(store *state.Store, agent *Agent, sessionName, modelName string, content string) {
	// 1. PID is already populated from tmux
	if agent.PID == 0 {
		return // Cannot do much without PID
	}

	// 2. Get Child PID (delegated to shared process package)

	childPID := process.GetChildPID(agent.PID)
	if childPID > 0 {
		agent.ChildPID = childPID
	}

	// 3. Process State
	targetPID := agent.ChildPID
	if targetPID == 0 {
		targetPID = agent.PID
	}
	state, stateName, err := process.GetProcessState(targetPID)
	if err == nil {
		agent.ProcessState = state
		agent.ProcessStateName = stateName
	}

	// 4. Memory
	mem, err := getProcessMemoryMB(targetPID)
	if err == nil {
		agent.MemoryMB = mem
	}

	// 5. Output analysis
	// We use the content passed in from the caller (already captured once)
	if content != "" {
		// Rate limit
		detected, match := detectRateLimit(content, agent.Type)
		agent.RateLimitDetected = detected
		agent.RateLimitMatch = match

		// Output activity. The in-process tracker only has a baseline for
		// panes this process has already looked at; a fresh CLI invocation
		// starts with none, so it reports no activity rather than fabricating
		// a "just changed" reading (#288).
		observedAt := time.Now().UTC()
		lastOutputTS, linesDelta := updateActivity(agent.Pane, content)

		// Durable output-change sequence (#246). agent.Pane carries the tmux
		// pane ID on this path, matching the scope used by --robot-activity.
		agent.OutputSequence = observeOutputSequenceWithStore(store, sessionName, agent.Pane, content, observedAt)

		if lastOutputTS.IsZero() {
			// No in-process baseline: fall back to the durable sequence, which
			// survives across CLI processes. A sequence advance during THIS
			// observation means the tail changed since the previous observer
			// looked, which is real output evidence; an older changed_at is a
			// last-output clock without a line delta; no changed_at at all
			// leaves the pane without an output clock so the classifier must
			// decide from the captured tail alone.
			if changedAt, ok := outputSequenceChangedAt(agent.OutputSequence); ok {
				lastOutputTS = changedAt
				if agent.OutputSequence.advanced {
					linesDelta = 1
				}
			}
		}
		agent.LastOutputTS = lastOutputTS
		agent.OutputLinesSinceLast = linesDelta
		if !agent.LastOutputTS.IsZero() {
			agent.SecondsSinceOutput = int(time.Since(agent.LastOutputTS).Seconds())
		}

		// Composer visibility (bd-v8dqd).
		composer := tmux.InspectComposer(content, tmux.AgentType(agent.Type))
		agent.UnsubmittedInput = composer.HoldsText
		agent.QueuedMessages = composer.QueuedMessages

		if modelName != "" {
			enrichAgentContext(agent, modelName, content, nil)
		}
	}
}

// enrichAgentContext shares context attribution between live snapshots and
// persisted projections. The pane's own gauge wins, followed by its attributed
// transcript, then a scrollback estimate. Missing evidence clears old readings.
func enrichAgentContext(agent *Agent, modelName, content string, transcript *ntmctx.TranscriptUsage) {
	agent.ContextTokens = 0
	agent.ContextLimit = 0
	agent.ContextPercent = 0
	agent.ContextModel = ""
	if agent.CaptureError != "" || isNonAgentPaneType(agent.Type) {
		return
	}
	if modelName != "" && strings.TrimSpace(content) != "" {
		if usage := tokens.GetUsageInfo(content, modelName); usage != nil && usage.ContextLimit > 0 {
			agent.ContextTokens = usage.EstimatedTokens
			agent.ContextLimit = usage.ContextLimit
			agent.ContextPercent = usage.UsagePercent
			agent.ContextModel = usage.Model
		}
	}
	cleanCapture := status.StripANSI(content)
	now := time.Now()
	usage, fromGauge := ompStatusBarUsage(agent.Type, cleanCapture, now)
	if !fromGauge {
		usage, fromGauge = opencodeStatusBarUsage(agent.Type, cleanCapture, agent.ContextLimit, now)
	}
	if !fromGauge {
		usage, fromGauge = piStatusBarUsage(agent.Type, cleanCapture, now)
	}
	if !fromGauge {
		usage = transcript
	}
	if usage == nil || usage.Tokens < 0 {
		return
	}
	model, percent, limit, _ := transcriptContextReading(modelName, usage)
	if limit <= 0 {
		return
	}
	if fromGauge {
		// Match --robot-context's exact whole-percent gauge arithmetic.
		percent = float64(usage.Tokens) * 100 / float64(limit)
	}
	agent.ContextTokens = usage.Tokens
	agent.ContextLimit = limit
	agent.ContextPercent = percent
	agent.ContextModel = model
}

func contextPercentForAgent(agent *Agent) *float64 {
	if agent == nil || agent.ContextLimit <= 0 || agent.CaptureError != "" || isNonAgentPaneType(agent.Type) {
		return nil
	}
	percent := agent.ContextPercent
	if percent < 0 || math.IsNaN(percent) || math.IsInf(percent, 0) {
		return nil
	}
	return &percent
}

func getProcessMemoryMB(pid int) (int, error) {
	if pid <= 0 {
		return 0, fmt.Errorf("invalid pid %d", pid)
	}
	// Try /proc first (Linux)
	if data, err := os.ReadFile(fmt.Sprintf("/proc/%d/status", pid)); err == nil {
		for _, line := range strings.Split(string(data), "\n") {
			if strings.HasPrefix(line, "VmRSS:") {
				// Format: "VmRSS:    123456 kB"
				parts := strings.Fields(line)
				if len(parts) >= 2 {
					kb, _ := strconv.Atoi(parts[1])
					return kb / 1024, nil
				}
			}
		}
	} else if runtime.GOOS == "linux" && (errors.Is(err, os.ErrNotExist) || errors.Is(err, syscall.ESRCH)) && process.HasProcFS() {
		return 0, fmt.Errorf("failed to get memory for pid %d: %w", pid, err)
	}

	// Native path (darwin/windows): gopsutil answers RSS via libproc /
	// process snapshot without spawning a subprocess. Robot status calls
	// this once per pane, serially, so a ~300ms `ps` spawn per pane is a
	// visible chunk of the canonical surface's wall time (bd-4479y).
	if proc, err := gopsprocess.NewProcess(int32(pid)); err == nil {
		if mem, err := proc.MemoryInfo(); err == nil && mem != nil && mem.RSS > 0 {
			return int(mem.RSS / (1024 * 1024)), nil
		}
	}

	// Fallback to ps (macOS and Linux)
	// 'rss' is resident set size in kilobytes
	psCtx, psCancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer psCancel()
	cmd := exec.CommandContext(psCtx, "ps", "-o", "rss=", "-p", strconv.Itoa(pid))
	cmd.WaitDelay = time.Second
	out, err := cmd.Output()
	if err == nil {
		kbStr := strings.TrimSpace(string(out))
		if kbStr != "" {
			kb, _ := strconv.Atoi(kbStr)
			return kb / 1024, nil
		}
	}

	return 0, fmt.Errorf("failed to get memory for pid %d", pid)
}

func detectRateLimit(content string, agentType string) (bool, string) {
	// Apply the same current-frame evidence used by health and is-working
	// before broad status patterns can match historical tool output or prose.
	if agent.AgentType(agentType).Canonical() == agent.AgentTypeAntigravity {
		content = agent.AntigravityRateLimitOutput(content, 0)
	}
	cleaned := strings.TrimSpace(content)
	for _, pattern := range rateLimitPatterns {
		if match := pattern.FindString(cleaned); match != "" {
			return true, match
		}
	}
	if normalizeAgentType(agentType) == "codex" {
		for _, pattern := range codexRateLimitPatterns {
			if match := pattern.FindString(cleaned); match != "" {
				return true, match
			}
		}
	}
	if detection := ratelimit.DetectRateLimitForAgent(cleaned, agentType); detection.RateLimited {
		if detection.ExitCode == 429 {
			return true, "429"
		}
		return true, "rate limit"
	}
	return false, ""
}

func updateActivity(paneID, content string) (time.Time, int) {
	outputStateMu.Lock()
	defer outputStateMu.Unlock()

	currentLines := util.CountNonEmptyLines(content)
	state, ok := paneStates[paneID]
	if !ok {
		// First observation in this process: record the baseline but report
		// no activity. There is no prior capture to diff against, so neither
		// the timestamp nor the line count is evidence of output — treating
		// the whole visible buffer as "lines written just now" is what made
		// every pane look busy on each fresh --robot-status process (#288).
		paneStates[paneID] = &paneState{
			lastHash:      content,
			lastLineCount: currentLines,
		}
		return time.Time{}, 0
	}

	linesDelta := currentLines - state.lastLineCount
	if linesDelta < 0 {
		// Buffer wrap or clear - treat as reset
		linesDelta = currentLines
	} else if linesDelta == 0 && state.lastHash != content {
		// Output changed but line count stayed flat (window shift). Signal activity.
		linesDelta = 1
	}

	if state.lastHash != content {
		state.lastTS = time.Now()
		state.lastHash = content
	}
	state.lastLineCount = currentLines

	return state.lastTS, linesDelta
}

// outputSequenceChangedAt extracts the durable last-change timestamp carried
// by an output-sequence observation. ok is false when the scope has never
// advanced (first observation ever, or the store is unavailable).
func outputSequenceChangedAt(info *OutputSequenceInfo) (time.Time, bool) {
	if info == nil || info.ChangedAt == "" {
		return time.Time{}, false
	}
	ts, err := time.Parse(time.RFC3339, info.ChangedAt)
	if err != nil {
		return time.Time{}, false
	}
	return ts.UTC(), true
}
