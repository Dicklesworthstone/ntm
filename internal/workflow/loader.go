// Package workflow provides workflow template definitions and coordination for multi-agent patterns.
package workflow

import (
	"embed"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"github.com/BurntSushi/toml"

	"github.com/Dicklesworthstone/ntm/internal/agent"
)

//go:embed builtins/*.toml
var builtinFS embed.FS

// Loader loads workflow templates from multiple sources with proper precedence.
type Loader struct {
	// UserConfigDir is the user config directory (default: ~/.config/ntm)
	UserConfigDir string
	// ProjectDir is the current project directory (for .ntm/workflows/)
	ProjectDir string
}

// NewLoader creates a new workflow template loader with default paths.
func NewLoader() *Loader {
	userConfigDir := defaultUserConfigDir()
	projectDir, _ := os.Getwd()
	return &Loader{
		UserConfigDir: userConfigDir,
		ProjectDir:    projectDir,
	}
}

// defaultUserConfigDir returns the default user config directory.
func defaultUserConfigDir() string {
	if xdg := os.Getenv("XDG_CONFIG_HOME"); xdg != "" {
		return filepath.Join(xdg, "ntm")
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return ""
	}
	return filepath.Join(home, ".config", "ntm")
}

// builtinWorkflows returns the built-in workflow templates.
func builtinWorkflows() ([]WorkflowTemplate, error) {
	entries, err := builtinFS.ReadDir("builtins")
	if err != nil {
		return nil, fmt.Errorf("read builtins dir: %w", err)
	}

	var workflows []WorkflowTemplate
	for _, entry := range entries {
		if entry.IsDir() || !strings.HasSuffix(entry.Name(), ".toml") {
			continue
		}

		content, err := builtinFS.ReadFile(filepath.Join("builtins", entry.Name()))
		if err != nil {
			return nil, fmt.Errorf("read %s: %w", entry.Name(), err)
		}

		tmpls, err := parseWorkflowsFromContent(string(content))
		if err != nil {
			return nil, fmt.Errorf("parse %s: %w", entry.Name(), err)
		}
		for i := range tmpls {
			tmpls[i].Source = "builtin"
			workflows = append(workflows, tmpls[i])
		}
	}

	return workflows, nil
}

// parseWorkflowsFromContent parses workflows from TOML content.
// It handles both single workflow format and workflows array format.
func parseWorkflowsFromContent(content string) ([]WorkflowTemplate, error) {
	// Try workflows array format first (used by builtins)
	var wf WorkflowsFile
	md, err := toml.Decode(content, &wf)
	if err == nil && len(wf.Workflows) > 0 {
		if fields := undecodedWorkflowFields(md); len(fields) > 0 {
			return nil, fmt.Errorf("unknown field(s): %s", strings.Join(fields, ", "))
		}
		return validateWorkflows(wf.Workflows)
	}

	// Try single workflow format
	var tmpl WorkflowTemplate
	md, err = toml.Decode(content, &tmpl)
	if err != nil {
		return nil, fmt.Errorf("parse TOML: %w", err)
	}
	if fields := undecodedWorkflowFields(md); len(fields) > 0 {
		return nil, fmt.Errorf("unknown field(s): %s", strings.Join(fields, ", "))
	}
	return validateWorkflows([]WorkflowTemplate{tmpl})
}

func validateWorkflows(workflows []WorkflowTemplate) ([]WorkflowTemplate, error) {
	for i := range workflows {
		if err := workflows[i].Validate(); err != nil {
			return nil, fmt.Errorf("validate workflow[%d]: %w", i, err)
		}
	}
	return workflows, nil
}

// LoadAll loads workflow templates from all sources with proper precedence.
// Order: builtin < user (~/.config/ntm/workflows/) < project (.ntm/workflows/)
// Later sources override earlier ones by name.
func (l *Loader) LoadAll() ([]WorkflowTemplate, error) {
	workflows := make(map[string]WorkflowTemplate)

	// 1. Load builtin workflows
	builtins, err := builtinWorkflows()
	if err != nil {
		return nil, fmt.Errorf("load builtins: %w", err)
	}
	for _, w := range builtins {
		workflows[w.Name] = w
	}

	// 2. Load user workflows (allow user-owned dotfiles symlinks; enforce regular-file size cap)
	if strings.TrimSpace(l.UserConfigDir) != "" {
		userDir := filepath.Join(l.UserConfigDir, "workflows")
		if userWorkflows, err := loadFromDir("", userDir, "user"); err == nil {
			for _, w := range userWorkflows {
				workflows[w.Name] = w
			}
		} else if !errors.Is(err, os.ErrNotExist) {
			return nil, err
		}
	}

	// 3. Load project workflows (highest priority; strictly confined under ProjectDir)
	if strings.TrimSpace(l.ProjectDir) != "" {
		projectDir := filepath.Join(l.ProjectDir, ".ntm", "workflows")
		if projectWorkflows, err := loadFromDir(l.ProjectDir, projectDir, "project"); err == nil {
			for _, w := range projectWorkflows {
				workflows[w.Name] = w
			}
		} else if !errors.Is(err, os.ErrNotExist) {
			return nil, err
		}
	}

	// Convert map to slice, preserving reasonable order (builtins first)
	result := make([]WorkflowTemplate, 0, len(workflows))

	// Add builtins first in original order
	builtinNames := []string{"red-green", "review-pipeline", "specialist-team", "parallel-explore"}
	for _, name := range builtinNames {
		if workflow, ok := workflows[name]; ok {
			result = append(result, workflow)
			delete(workflows, name)
		}
	}

	// Add remaining workflows (user/project-defined) in deterministic order
	var remainingNames []string
	for name := range workflows {
		remainingNames = append(remainingNames, name)
	}
	sort.Strings(remainingNames)

	for _, name := range remainingNames {
		result = append(result, workflows[name])
	}

	return result, nil
}

const maxWorkflowFileBytes = 2 << 20 // 2 MiB cap for TOML workflow definitions

func resolveContainedWorkflowPath(dir, candidate string) (string, error) {
	if _, err := os.Lstat(candidate); err != nil {
		return "", err
	}
	baseAbs, err := filepath.Abs(dir)
	if err != nil {
		return "", err
	}
	baseReal, err := filepath.EvalSymlinks(baseAbs)
	if err != nil {
		return "", err
	}
	candAbs, err := filepath.Abs(candidate)
	if err != nil {
		return "", err
	}
	resolved, err := filepath.EvalSymlinks(candAbs)
	if err != nil {
		if os.IsNotExist(err) {
			return "", fmt.Errorf("dangling symlink %q cannot be verified under %q", candidate, dir)
		}
		return "", err
	}
	rel, err := filepath.Rel(baseReal, resolved)
	if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) || filepath.IsAbs(rel) {
		return "", fmt.Errorf("workflow path %q escapes directory %q", candidate, dir)
	}
	return resolved, nil
}

func readBoundedRegularFile(path string, maxBytes int64) ([]byte, error) {
	info, err := os.Stat(path)
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() {
		return nil, fmt.Errorf("%s is not a regular file", path)
	}
	if info.Size() > maxBytes {
		return nil, fmt.Errorf("%s exceeds %d-byte limit", path, maxBytes)
	}
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	data, err := io.ReadAll(io.LimitReader(f, maxBytes+1))
	if err != nil {
		return nil, err
	}
	if int64(len(data)) > maxBytes {
		return nil, fmt.Errorf("%s exceeds %d-byte limit", path, maxBytes)
	}
	return data, nil
}

// loadFromDir loads workflow templates from dir. When rootDir is non-empty
// (project tier), both dir and every file inside must resolve within rootDir.
func loadFromDir(rootDir, dir, source string) ([]WorkflowTemplate, error) {
	if _, err := os.Lstat(dir); err != nil {
		return nil, err
	}
	if strings.TrimSpace(rootDir) != "" {
		if _, err := resolveContainedWorkflowPath(rootDir, dir); err != nil {
			return nil, fmt.Errorf("resolving workflow directory %s: %w", dir, err)
		}
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil, err
	}

	var workflows []WorkflowTemplate
	for _, entry := range entries {
		if entry.IsDir() || !strings.HasSuffix(entry.Name(), ".toml") {
			continue
		}

		path := filepath.Join(dir, entry.Name())
		targetPath := path
		if strings.TrimSpace(rootDir) != "" {
			resolved, err := resolveContainedWorkflowPath(rootDir, path)
			if err != nil {
				if errors.Is(err, os.ErrNotExist) {
					continue
				}
				return nil, fmt.Errorf("resolving workflow %s: %w", path, err)
			}
			targetPath = resolved
		}
		content, err := readBoundedRegularFile(targetPath, maxWorkflowFileBytes)
		if err != nil {
			if errors.Is(err, os.ErrNotExist) {
				continue
			}
			return nil, fmt.Errorf("reading workflow %s: %w", path, err)
		}

		tmpls, err := parseWorkflowsFromContent(string(content))
		if err != nil {
			return nil, fmt.Errorf("parsing workflow %s: %w", path, err)
		}
		for i := range tmpls {
			tmpls[i].Source = source
			workflows = append(workflows, tmpls[i])
		}
	}

	return workflows, nil
}

// Get returns a workflow template by name, or nil if not found.
func (l *Loader) Get(name string) (*WorkflowTemplate, error) {
	workflows, err := l.LoadAll()
	if err != nil {
		return nil, err
	}

	for _, w := range workflows {
		if strings.EqualFold(w.Name, name) {
			return &w, nil
		}
	}

	return nil, fmt.Errorf("%w: %s", ErrWorkflowNotFound, name)
}

// ErrWorkflowNotFound distinguishes "no template by that name" from a load
// failure (e.g. a malformed user TOML aborting LoadAll) so callers don't
// report a parse error as a missing workflow.
var ErrWorkflowNotFound = errors.New("workflow template not found")

// BuiltinNames returns the names of all builtin workflow templates.
func BuiltinNames() []string {
	return []string{"red-green", "review-pipeline", "specialist-team", "parallel-explore"}
}

// SourceDescription returns a human-readable description of the source.
func SourceDescription(source string) string {
	switch source {
	case "builtin":
		return "Built-in"
	case "user":
		return "User (~/.config/ntm/workflows/)"
	case "project":
		return "Project (.ntm/workflows/)"
	default:
		return source
	}
}

// ProfileToAgentType maps a workflow profile name to an agent type.
// Known mappings:
//   - "claude", "cc", "claude-code" → "cc"
//   - "codex", "cod", "codex-cli" → "cod"
//   - "gemini", "gmi", "gemini-cli" → "gmi"
//   - Registered plugin names retain their own agent type
//   - Other profiles default to "cc" (Claude Code)
func ProfileToAgentType(profile string) string {
	switch agent.AgentType(strings.TrimSpace(profile)).Canonical() {
	case agent.AgentTypeClaudeCode:
		return string(agent.AgentTypeClaudeCode)
	case agent.AgentTypeCodex:
		return string(agent.AgentTypeCodex)
	case agent.AgentTypeGemini:
		return string(agent.AgentTypeGemini)
	case agent.AgentTypeAntigravity:
		return string(agent.AgentTypeAntigravity)
	case agent.AgentTypeGrok:
		return string(agent.AgentTypeGrok)
	case agent.AgentTypeOpencode:
		return string(agent.AgentTypeOpencode)
	case agent.AgentTypeOmp:
		return string(agent.AgentTypeOmp)
	case agent.AgentTypePi:
		return string(agent.AgentTypePi)
	case agent.AgentTypeCursor:
		return string(agent.AgentTypeCursor)
	case agent.AgentTypeWindsurf:
		return string(agent.AgentTypeWindsurf)
	case agent.AgentTypeAider:
		return string(agent.AgentTypeAider)
	case agent.AgentTypeOllama:
		return string(agent.AgentTypeOllama)
	default:
		if agent.IsPluginType(agent.AgentType(profile)) {
			return strings.ToLower(strings.TrimSpace(profile))
		}
		// Default to Claude for unknown profiles (most capable agent)
		return string(agent.AgentTypeClaudeCode)
	}
}

// AgentCounts returns a map of agent type to count based on template agents.
// This enables integration with the spawn command.
func (t *WorkflowTemplate) AgentCounts() map[string]int {
	counts := make(map[string]int)
	for _, agent := range t.Agents {
		agentType := ProfileToAgentType(agent.Profile)
		count := agent.Count
		if count == 0 {
			count = 1 // Default to 1 if not specified
		}
		counts[agentType] += count
	}
	return counts
}
