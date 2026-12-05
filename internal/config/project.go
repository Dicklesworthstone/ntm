package config

import (
	"bytes"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"text/template"
	"time"

	"github.com/BurntSushi/toml"
)

const maxProjectConfigBytes = 2 << 20 // 2 MiB cap for .ntm/config.toml & palette markdown

func readBoundedRegularConfigFile(path string, maxBytes int64) ([]byte, error) {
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

func verifySymlinkContainedUnder(rootDir, candidate string) error {
	rootAbs, err := filepath.Abs(rootDir)
	if err != nil {
		return err
	}
	rootReal, err := filepath.EvalSymlinks(rootAbs)
	if err != nil {
		return err
	}
	candAbs, err := filepath.Abs(candidate)
	if err != nil {
		return err
	}
	// Resolve candidate or nearest existing ancestor so symlinked .ntm/ dirs are
	// caught even when the leaf file/dir does not exist yet.
	cur := candAbs
	for {
		if resolved, err := filepath.EvalSymlinks(cur); err == nil {
			rel, relErr := filepath.Rel(rootReal, resolved)
			if relErr != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) || filepath.IsAbs(rel) {
				return fmt.Errorf("path %q escapes project directory %q", candidate, rootDir)
			}
			return nil
		} else if !os.IsNotExist(err) {
			return err
		} else if linfo, lerr := os.Lstat(cur); lerr == nil && linfo.Mode()&os.ModeSymlink != 0 {
			return fmt.Errorf("dangling symlink %q cannot be verified under project directory %q", cur, rootDir)
		}
		parent := filepath.Dir(cur)
		if parent == cur {
			return nil
		}
		cur = parent
	}
}

// ProjectConfig represents the structure of .ntm/config.toml
type ProjectConfig struct {
	Project      ProjectMeta         `toml:"project"`
	Defaults     ProjectDefaults     `toml:"defaults"`
	Alerts       *ProjectAlerts      `toml:"alerts"`
	Palette      ProjectPalette      `toml:"palette"`
	PaletteState PaletteState        `toml:"palette_state"`
	Templates    ProjectTemplates    `toml:"templates"`
	Agents       AgentConfig         `toml:"agents"`
	Assign       ProjectAssign       `toml:"assign"`
	Integrations ProjectIntegrations `toml:"integrations"`
}

// ProjectMeta holds basic project metadata.
type ProjectMeta struct {
	Name    string `toml:"name"`
	Created string `toml:"created"`
}

// ProjectIntegrations declares optional integrations for the project.
type ProjectIntegrations struct {
	AgentMail             *bool  `toml:"agent_mail"`
	AgentMailProjectKey   string `toml:"agent_mail_project_key"`
	AgentMailRegistered   *bool  `toml:"agent_mail_registered"`
	AgentMailRegisteredAt string `toml:"agent_mail_registered_at"`
	Beads                 *bool  `toml:"beads"`
	CASS                  *bool  `toml:"cass"`
	CM                    *bool  `toml:"cm"`
}

// ProjectDefaults holds default settings for the project
type ProjectDefaults struct {
	Agents map[string]int `toml:"agents"` // e.g., { cc = 2, cod = 1 }
}

// ProjectAssign holds the assignment settings that repositories may safely
// add to the global configuration. Project labels can add operator gates but
// cannot remove the user's global gates, and a project's work-source policy
// can tighten the user's but never loosen it. A project's label_agent_types
// entry replaces the global entry for the same label; other global entries
// stay in force.
type ProjectAssign struct {
	OperatorGatedLabels []string            `toml:"operator_gated_labels"`
	LabelAgentTypes     map[string][]string `toml:"label_agent_types"`
	WorkSource          WorkSourceConfig    `toml:"work_source"`
}

// ProjectAlerts holds project-scoped alert overrides. Pointer fields preserve
// the distinction between "unset" and explicit zero/false values.
type ProjectAlerts struct {
	Enabled                 *bool    `toml:"enabled"`
	AgentStuckMinutes       *int     `toml:"agent_stuck_minutes"`
	DiskLowThresholdGB      *float64 `toml:"disk_low_threshold_gb"`
	DiskFullHorizonHours    *float64 `toml:"disk_full_horizon_hours"`
	MailBacklogThreshold    *int     `toml:"mail_backlog_threshold"`
	BeadStaleHours          *int     `toml:"bead_stale_hours"`
	ContextWarningThreshold *float64 `toml:"context_warning_threshold"`
	ResolvedPruneMinutes    *int     `toml:"resolved_prune_minutes"`
}

// ProjectPalette holds palette configuration
type ProjectPalette struct {
	File string `toml:"file"` // Path to palette.md relative to .ntm/
}

// ProjectTemplates holds template configuration
type ProjectTemplates struct {
	Dir string `toml:"dir"` // Path to templates dir relative to .ntm/
}

// ProjectInitResult captures what init created.
type ProjectInitResult struct {
	ProjectDir   string
	NTMDir       string
	CreatedDirs  []string
	CreatedFiles []string
}

// FindProjectConfig searches for .ntm/config.toml starting from dir and going up.
// Returns the directory containing .ntm/ and the loaded config.
func FindProjectConfig(startDir string) (string, *ProjectConfig, error) {
	dir, err := filepath.Abs(startDir)
	if err != nil {
		return "", nil, err
	}

	for {
		configPath := filepath.Join(dir, ".ntm", "config.toml")
		info, statErr := os.Lstat(configPath)
		switch {
		case statErr == nil:
			if err := verifySymlinkContainedUnder(dir, configPath); err != nil {
				return dir, nil, fmt.Errorf("resolving project config %s: %w", configPath, err)
			}
			if info.Mode()&os.ModeSymlink != 0 {
				info, statErr = os.Stat(configPath)
				if statErr != nil {
					return dir, nil, fmt.Errorf("resolving project config %s: %w", configPath, statErr)
				}
			}
			if !info.Mode().IsRegular() {
				return dir, nil, fmt.Errorf("project config %s is not a regular file", configPath)
			}
			cfg, err := LoadProjectConfig(configPath)
			return dir, cfg, err
		case os.IsNotExist(statErr):
			// Keep walking only when the entry is genuinely absent. Other lookup
			// failures must remain visible to strict safety-policy callers.
		default:
			return dir, nil, fmt.Errorf("inspecting project config %s: %w", configPath, statErr)
		}

		parent := filepath.Dir(dir)
		if parent == dir {
			return "", nil, nil // Reached root, no config found
		}
		dir = parent
	}
}

// LoadProjectConfig loads a project configuration from a file
func LoadProjectConfig(path string) (*ProjectConfig, error) {
	data, err := readBoundedRegularConfigFile(path, maxProjectConfigBytes)
	if err != nil {
		return nil, err
	}

	var cfg ProjectConfig
	md, err := toml.Decode(string(data), &cfg)
	if err != nil {
		return nil, fmt.Errorf("parsing project config: %w", err)
	}
	if fields := undecodedProjectConfigFields(md); len(fields) > 0 {
		return nil, fmt.Errorf("parsing project config: unknown field(s): %s", strings.Join(fields, ", "))
	}

	return &cfg, nil
}

func undecodedProjectConfigFields(md toml.MetaData) []string {
	keys := md.Undecoded()
	if len(keys) == 0 {
		return nil
	}
	fields := make([]string, 0, len(keys))
	for _, key := range keys {
		fields = append(fields, key.String())
	}
	sort.Strings(fields)
	return fields
}

// ResolveProjectPalettePath resolves a configured project palette file path using
// the same rules as runtime loading: prefer .ntm/<file>, then fall back to the
// project root. Unsafe relative paths are rejected.
func ResolveProjectPalettePath(projectDir string, cfg *ProjectConfig) (string, error) {
	if cfg == nil {
		return "", nil
	}
	paletteFile := strings.TrimSpace(cfg.Palette.File)
	if paletteFile == "" {
		return "", nil
	}

	cleanFile := filepath.Clean(paletteFile)
	if isUnsafeProjectRelativePath(cleanFile) {
		return "", fmt.Errorf("unsafe project palette path: %s", cfg.Palette.File)
	}

	ntmPath := filepath.Join(projectDir, ".ntm", cleanFile)
	if info, err := os.Stat(ntmPath); err == nil && !info.IsDir() {
		if err := verifySymlinkContainedUnder(projectDir, ntmPath); err != nil {
			return "", fmt.Errorf("unsafe project palette path %s: %w", cfg.Palette.File, err)
		}
		return ntmPath, nil
	}

	rootPath := filepath.Join(projectDir, cleanFile)
	if err := verifySymlinkContainedUnder(projectDir, rootPath); err != nil {
		return "", fmt.Errorf("unsafe project palette path %s: %w", cfg.Palette.File, err)
	}
	return rootPath, nil
}

// ResolveProjectTemplatesDir resolves the project templates directory using the
// same path safety rules as runtime loading. If the configured path is unsafe,
// the default .ntm/templates directory is returned alongside an error.
func ResolveProjectTemplatesDir(projectDir string, cfg *ProjectConfig) (string, error) {
	defaultDir := filepath.Join(projectDir, ".ntm", "templates")
	if cfg == nil {
		return defaultDir, nil
	}

	templatesDir := strings.TrimSpace(cfg.Templates.Dir)
	if templatesDir == "" {
		return defaultDir, nil
	}
	if filepath.IsAbs(templatesDir) {
		return defaultDir, fmt.Errorf("unsafe project templates path: %s", cfg.Templates.Dir)
	}

	baseDir := filepath.Join(projectDir, ".ntm")
	candidate := filepath.Join(baseDir, filepath.Clean(templatesDir))

	absBase, err := filepath.Abs(baseDir)
	if err != nil {
		return defaultDir, err
	}
	absCandidate, err := filepath.Abs(candidate)
	if err != nil {
		return defaultDir, err
	}
	rel, err := filepath.Rel(absBase, absCandidate)
	if err != nil {
		return defaultDir, err
	}
	if strings.HasPrefix(rel, "..") || strings.HasPrefix(rel, string(filepath.Separator)) {
		return defaultDir, fmt.Errorf("unsafe project templates path: %s", cfg.Templates.Dir)
	}
	if err := verifySymlinkContainedUnder(projectDir, candidate); err != nil {
		return defaultDir, fmt.Errorf("unsafe project templates path %s: %w", cfg.Templates.Dir, err)
	}
	return candidate, nil
}

func isUnsafeProjectRelativePath(cleanPath string) bool {
	if cleanPath == "" {
		return false
	}
	if filepath.IsAbs(cleanPath) {
		return true
	}
	parentPrefix := ".." + string(filepath.Separator)
	return cleanPath == ".." || strings.HasPrefix(cleanPath, parentPrefix)
}

// InitProjectConfig initializes .ntm configuration for the current directory.
// If force is true, it overwrites .ntm/config.toml if it already exists.
func InitProjectConfig(force bool) error {
	cwd, err := os.Getwd()
	if err != nil {
		return err
	}

	result, err := InitProjectConfigAt(cwd, force)
	if err != nil {
		return err
	}

	slog.Info("initialized project config", "dir", result.NTMDir)
	return nil
}

// InitProjectConfigAt initializes .ntm configuration for the provided directory.
// If force is true, it overwrites .ntm/config.toml if it already exists.
func InitProjectConfigAt(projectDir string, force bool) (*ProjectInitResult, error) {
	if projectDir == "" {
		return nil, fmt.Errorf("project directory is required")
	}

	absDir, err := filepath.Abs(projectDir)
	if err != nil {
		return nil, fmt.Errorf("resolve project directory: %w", err)
	}

	info, err := os.Stat(absDir)
	if err != nil {
		return nil, fmt.Errorf("project directory not found: %w", err)
	}
	if !info.IsDir() {
		return nil, fmt.Errorf("project path is not a directory: %s", absDir)
	}

	result := &ProjectInitResult{
		ProjectDir: absDir,
		NTMDir:     filepath.Join(absDir, ".ntm"),
	}

	if _, err := os.Stat(result.NTMDir); os.IsNotExist(err) {
		result.CreatedDirs = append(result.CreatedDirs, result.NTMDir)
	}
	if err := os.MkdirAll(result.NTMDir, 0755); err != nil {
		return nil, fmt.Errorf("creating .ntm directory: %w", err)
	}

	// Create config.toml (or skip if it already exists and force is false).
	configPath := filepath.Join(result.NTMDir, "config.toml")
	configExists := false
	if _, err := os.Stat(configPath); err == nil {
		if !force {
			configExists = true
		}
	}

	if !configExists {
		projectName := filepath.Base(absDir)
		created := time.Now().UTC().Format(time.RFC3339)
		content, err := renderProjectConfig(projectName, created)
		if err != nil {
			return nil, fmt.Errorf("rendering config.toml: %w", err)
		}
		if err := os.WriteFile(configPath, content, 0644); err != nil {
			return nil, fmt.Errorf("writing config.toml: %w", err)
		}
		result.CreatedFiles = append(result.CreatedFiles, configPath)
	}

	// Create palette.md scaffold
	palettePath := filepath.Join(result.NTMDir, "palette.md")
	if _, err := os.Stat(palettePath); os.IsNotExist(err) {
		paletteContent := `# Project Commands

## Project
### build | Build Project
make build

### test | Run Tests
go test ./...
`
		if err := os.WriteFile(palettePath, []byte(paletteContent), 0644); err != nil {
			return nil, fmt.Errorf("writing palette.md: %w", err)
		}
		result.CreatedFiles = append(result.CreatedFiles, palettePath)
	}

	// Create templates dir
	templatesDir := filepath.Join(result.NTMDir, "templates")
	if _, err := os.Stat(templatesDir); os.IsNotExist(err) {
		result.CreatedDirs = append(result.CreatedDirs, templatesDir)
	}
	if err := os.MkdirAll(templatesDir, 0755); err != nil {
		return nil, fmt.Errorf("creating templates dir: %w", err)
	}

	// Create pipelines dir
	pipelinesDir := filepath.Join(result.NTMDir, "pipelines")
	if _, err := os.Stat(pipelinesDir); os.IsNotExist(err) {
		result.CreatedDirs = append(result.CreatedDirs, pipelinesDir)
	}
	if err := os.MkdirAll(pipelinesDir, 0755); err != nil {
		return nil, fmt.Errorf("creating pipelines dir: %w", err)
	}

	// Create personas.toml scaffold
	personasPath := filepath.Join(result.NTMDir, "personas.toml")
	if _, err := os.Stat(personasPath); os.IsNotExist(err) {
		personaContent := `# Project personas for NTM
# Define specialized agent roles and behaviors here.
# Example:
# [[personas]]
# name = "architect"
# agent = "claude"
# description = "High-level design and architecture"
# system_prompt = """You are the architecture specialist..."""
`
		if err := os.WriteFile(personasPath, []byte(personaContent), 0644); err != nil {
			return nil, fmt.Errorf("writing personas.toml: %w", err)
		}
		result.CreatedFiles = append(result.CreatedFiles, personasPath)
	}

	return result, nil
}

func renderProjectConfig(projectName, created string) ([]byte, error) {
	const configTemplate = `# Project-specific NTM configuration
# Overrides global settings for this project

[project]
name = {{quote .ProjectName}}
created = {{quote .Created}}

[integrations]
agent_mail = true
beads = true
cass = true
cm = true

[defaults]
# Project-level spawn defaults. Use these instead of [agents], because
# project configs intentionally do not override agent command templates.
# agents = { cc = 2, cod = 1 }

[assign]
# Additional approval labels for this repository. These extend the user's
# global and NTM built-in gates; project config cannot remove a gate.
# operator_gated_labels = ["security-review", "legal-approval"]
# Send beads with these labels only to panes of the listed agent types.
# label_agent_types = { "fam:neon" = ["agy"], "fam:sol" = ["cc", "cod"] }

[palette]
# file = "palette.md"  # Relative to .ntm/

[palette_state]
# pinned = ["build", "test"]
# favorites = ["build"]

[templates]
# dir = "templates"    # Relative to .ntm/
`

	tmpl, err := template.New("project-config").Funcs(template.FuncMap{
		"quote": strconv.Quote,
	}).Parse(configTemplate)
	if err != nil {
		return nil, err
	}

	var buf bytes.Buffer
	if err := tmpl.Execute(&buf, map[string]string{
		"ProjectName": projectName,
		"Created":     created,
	}); err != nil {
		return nil, err
	}

	return buf.Bytes(), nil
}
