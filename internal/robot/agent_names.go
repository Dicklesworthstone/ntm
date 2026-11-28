package robot

import (
	"fmt"
	"strconv"
	"strings"
	"sync"

	"github.com/Dicklesworthstone/ntm/internal/agent"
	"github.com/Dicklesworthstone/ntm/internal/tmux"
)

// NATOAlphabet is the NATO phonetic alphabet used for generating agent names.
var NATOAlphabet = []string{
	"alpha", "bravo", "charlie", "delta", "echo", "foxtrot",
	"golf", "hotel", "india", "juliet", "kilo", "lima",
	"mike", "november", "oscar", "papa", "quebec", "romeo",
	"sierra", "tango", "uniform", "victor", "whiskey", "xray",
	"yankee", "zulu",
}

// agentTypePrefix maps agent type strings to their name prefixes.
var agentTypePrefix = map[string]string{
	"claude": "claude",
	"codex":  "codex",
	"gemini": "gemini",
	"user":   "user",
}

// AgentNameMap stores the mapping from agent names to pane references and back.
// It is safe for concurrent use.
type AgentNameMap struct {
	mu           sync.RWMutex
	nameToPane   map[string]string // name -> pane ref (e.g., "0.1")
	paneToName   map[string]string // pane ref -> name
	nameToType   map[string]string // name -> agent type
	sessionName  string
	natoIndex    int // next NATO alphabet index to use
	customNames  []string
	customOffset int // how many custom names have been consumed
}

// NewAgentNameMap creates a new empty AgentNameMap for the given session.
func NewAgentNameMap(sessionName string) *AgentNameMap {
	return &AgentNameMap{
		nameToPane:  make(map[string]string),
		paneToName:  make(map[string]string),
		nameToType:  make(map[string]string),
		sessionName: sessionName,
	}
}

// NewAgentNameMapWithCustomNames creates an AgentNameMap with user-supplied custom names.
// Custom names are used in order as agents are assigned names.
// If more agents exist than custom names, the NATO alphabet is used for the remainder.
func NewAgentNameMapWithCustomNames(sessionName string, customNames []string) *AgentNameMap {
	m := NewAgentNameMap(sessionName)
	m.customNames = customNames
	return m
}

// generateNameLocked is the lock-free version of GenerateName for internal use.
// Caller must hold m.mu.
func (m *AgentNameMap) generateNameLocked(agentType string) string {
	// Custom names identify launched agents, not the user pane.
	if agentType != "user" && m.customOffset < len(m.customNames) {
		name := m.customNames[m.customOffset]
		m.customOffset++
		return name
	}

	// Use NATO phonetic alphabet with agent type prefix
	prefix, ok := agentTypePrefix[agentType]
	if !ok {
		prefix = agentType
	}

	var natoWord string
	if m.natoIndex < len(NATOAlphabet) {
		natoWord = NATOAlphabet[m.natoIndex]
	} else {
		// Wrap around with numeric suffix for >26 agents
		idx := m.natoIndex % len(NATOAlphabet)
		cycle := m.natoIndex / len(NATOAlphabet)
		natoWord = fmt.Sprintf("%s-%d", NATOAlphabet[idx], cycle+1)
	}
	m.natoIndex++

	return fmt.Sprintf("%s-%s", prefix, natoWord)
}

// AssignNew generates a name for the agent type and assigns it to the pane reference.
// Returns the generated name.
func (m *AgentNameMap) AssignNew(agentType, paneRef string) string {
	m.mu.Lock()
	defer m.mu.Unlock()

	name := m.generateNameLocked(agentType)
	m.nameToPane[name] = paneRef
	m.paneToName[paneRef] = name
	m.nameToType[name] = agentType
	return name
}

// AllNames returns all assigned names sorted by pane reference.
func (m *AgentNameMap) AllNames() []AgentNameEntry {
	m.mu.RLock()
	defer m.mu.RUnlock()

	entries := make([]AgentNameEntry, 0, len(m.nameToPane))
	for name, pane := range m.nameToPane {
		entries = append(entries, AgentNameEntry{
			Name:      name,
			Pane:      pane,
			AgentType: m.nameToType[name],
		})
	}

	// Sort by pane reference for deterministic output
	sortAgentNameEntries(entries)
	return entries
}

// AgentNameEntry represents a single name-to-pane mapping.
type AgentNameEntry struct {
	Name      string `json:"name"`
	Pane      string `json:"pane"`
	AgentType string `json:"agent_type"`
}

// AgentNamesOutput is the structured JSON output for --robot-agent-names.
type AgentNamesOutput struct {
	RobotResponse
	Session string           `json:"session"`
	Agents  []AgentNameEntry `json:"agents"`
	Count   int              `json:"count"`
}

// GetAgentNames returns the agent name mapping for a session.
// It inspects the active tmux session and generates names for all agents found.
func GetAgentNames(sessionName string, customNames []string) (*AgentNamesOutput, error) {
	output := &AgentNamesOutput{
		RobotResponse: NewRobotResponse(true),
		Session:       sessionName,
		Agents:        []AgentNameEntry{}, // Always non-nil per envelope spec
	}

	if !tmuxInstalledFn() {
		output.RobotResponse = NewErrorResponse(
			fmt.Errorf("tmux is not installed"),
			ErrCodeDependencyMissing,
			"Install tmux to use agent naming",
		)
		return output, nil
	}

	if !tmuxSessionExistsFn(sessionName) {
		output.RobotResponse = NewErrorResponse(
			fmt.Errorf("session '%s' not found", sessionName),
			ErrCodeSessionNotFound,
			"Use 'ntm --robot-status' to see available sessions",
		)
		return output, nil
	}

	// Build name map from current session state
	nameMap := BuildNameMapFromSession(sessionName, customNames)
	output.Agents = nameMap.AllNames()
	output.Count = len(output.Agents)

	return output, nil
}

// PrintAgentNames outputs agent names as JSON and returns the process exit
// code (0 on success, nonzero when the envelope reports success:false — see
// ExitCodeForResponse and ntm#207/ntm#215). GetAgentNames reports failures
// like SESSION_NOT_FOUND as a structured envelope with a nil Go error, so the
// exit code must be derived from the envelope, not the error: returning nil
// here made `--robot-agent-names` exit 0 on missing sessions (ntm#215).
func PrintAgentNames(sessionName string, customNames []string) int {
	output, err := GetAgentNames(sessionName, customNames)
	if err != nil {
		if output == nil {
			response := NewErrorResponse(err, ErrCodeInternalError, "")
			return printLegacyRobotOutput(&response, response, 1, "robot agent names failed")
		}
		output.Success = false
		if output.Error == "" {
			output.Error = err.Error()
		}
		if output.ErrorCode == "" {
			output.ErrorCode = ErrCodeInternalError
		}
		return printLegacyRobotOutput(output, output.RobotResponse, 1, "robot agent names failed")
	}
	return printLegacyRobotOutput(output, output.RobotResponse, ExitCodeForResponse(output.RobotResponse), "robot agent names failed")
}

// BuildNameMapFromSession inspects a tmux session and generates names for each agent pane.
func BuildNameMapFromSession(sessionName string, customNames []string) *AgentNameMap {
	var nameMap *AgentNameMap
	if len(customNames) > 0 {
		nameMap = NewAgentNameMapWithCustomNames(sessionName, customNames)
	} else {
		nameMap = NewAgentNameMap(sessionName)
	}

	// Get panes from the session
	panes := tmuxGetPanesFn(sessionName)
	if panes == nil {
		return nameMap
	}

	for _, pane := range panes {
		agentType := resolveAgentTypeForNaming(pane)
		paneRef := fmt.Sprintf("%d.%d", pane.WindowIndex, pane.Index)
		nameMap.AssignNew(agentType, paneRef)
	}

	return nameMap
}

func resolveAgentTypeForNaming(pane tmuxPaneInfo) string {
	if resolved := ResolveAgentType(string(pane.Type)); resolved != "" && resolved != "unknown" {
		return resolved
	}
	if agentType := detectAgentTypeFromTitle(pane.Title); agentType != "" {
		return agentType
	}
	return "user"
}

// detectAgentTypeFromTitle extracts the agent type from a tmux pane title.
// Pane titles follow the format "SESSION__TYPE_NUM" (e.g., "myproj__cc_1").
func detectAgentTypeFromTitle(title string) string {
	lower := strings.ToLower(title)

	if idx := strings.LastIndex(lower, "__"); idx >= 0 && idx+2 < len(lower) {
		typePart := lower[idx+2:]
		if underscore := strings.IndexByte(typePart, '_'); underscore >= 0 {
			typePart = typePart[:underscore]
		}
		if canonical := agent.AgentType(typePart).Canonical(); canonical.IsValid() {
			return ResolveAgentType(string(canonical))
		}
	}

	if detected := DetectAgentType(lower); detected != "unknown" {
		return detected
	}
	if strings.Contains(lower, "user") {
		return "user"
	}
	return ""
}

// ParseCustomNames parses a comma-separated list of custom agent names.
func ParseCustomNames(namesList string) []string {
	if namesList == "" {
		return nil
	}
	parts := strings.Split(namesList, ",")
	names := make([]string, 0, len(parts))
	for _, p := range parts {
		trimmed := strings.TrimSpace(p)
		if trimmed != "" {
			names = append(names, trimmed)
		}
	}
	return names
}

// sortAgentNameEntries sorts entries by numeric (window, pane) reference for
// deterministic output ("0.2" before "0.10", "0.1" before "1.0").
func sortAgentNameEntries(entries []AgentNameEntry) {
	parseRef := func(ref string) (int, int, bool) {
		winStr, paneStr, ok := strings.Cut(ref, ".")
		if !ok {
			return 0, 0, false
		}
		w, err1 := strconv.Atoi(winStr)
		p, err2 := strconv.Atoi(paneStr)
		if err1 != nil || err2 != nil {
			return 0, 0, false
		}
		return w, p, true
	}
	for i := 0; i < len(entries); i++ {
		for j := i + 1; j < len(entries); j++ {
			wi, pi, oki := parseRef(entries[i].Pane)
			wj, pj, okj := parseRef(entries[j].Pane)
			swap := false
			if oki && okj {
				swap = wi > wj || (wi == wj && pi > pj)
			} else {
				swap = entries[i].Pane > entries[j].Pane
			}
			if swap {
				entries[i], entries[j] = entries[j], entries[i]
			}
		}
	}
}

// tmux wrapper function variables - testable via swapping.
// In production these point to real tmux implementations.
// Tests can override them to avoid requiring a real tmux instance.
var tmuxInstalledFn = func() bool { return tmuxIsInstalledReal() }
var tmuxSessionExistsFn = func(name string) bool { return tmuxSessionExistsReal(name) }
var tmuxGetPanesFn = func(session string) []tmuxPaneInfo { return tmuxGetPanesReal(session) }

// tmuxPaneInfo is a lightweight pane representation for naming purposes.
type tmuxPaneInfo struct {
	ID          string
	WindowIndex int
	Index       int
	Title       string
	Type        tmux.AgentType
}
