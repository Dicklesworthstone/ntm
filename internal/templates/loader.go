package templates

import (
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"

	"github.com/Dicklesworthstone/ntm/internal/config"
)

const maxTemplateFileBytes = 2 << 20 // 2 MiB cap for template markdown files

// Loader finds and loads templates from various sources.
type Loader struct {
	projectDir string // Project-specific templates directory
	userDir    string // User templates directory
}

// NewLoader creates a template loader with default paths.
func NewLoader() *Loader {
	projectDir := ".ntm/templates"
	if cwd, err := os.Getwd(); err == nil {
		projectDir = resolveProjectTemplateDir(cwd, "")
	}
	return &Loader{
		projectDir: projectDir,
		userDir:    getDefaultUserTemplateDir(),
	}
}

func resolveProjectTemplateDir(startDir, fallbackProjectRoot string) string {
	projectDir, projectCfg, err := config.FindProjectConfig(startDir)
	if err == nil && projectCfg != nil && projectDir != "" {
		return projectTemplateDirFromConfig(projectDir, projectCfg)
	}
	if fallbackProjectRoot != "" {
		return filepath.Join(fallbackProjectRoot, ".ntm", "templates")
	}
	return ".ntm/templates"
}

func projectTemplateDirFromConfig(projectDir string, cfg *config.ProjectConfig) string {
	templatesDir, err := config.ResolveProjectTemplatesDir(projectDir, cfg)
	if err != nil {
		return filepath.Join(projectDir, ".ntm", "templates")
	}
	return templatesDir
}

// getDefaultUserTemplateDir returns the default user templates directory.
func getDefaultUserTemplateDir() string {
	if xdg := os.Getenv("XDG_CONFIG_HOME"); xdg != "" {
		return filepath.Join(xdg, "ntm", "templates")
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return ""
	}
	return filepath.Join(home, ".config", "ntm", "templates")
}

func isNotExistErr(err error) bool {
	return err != nil && (os.IsNotExist(err) || errors.Is(err, fs.ErrNotExist))
}

// Load finds and loads a template by name.
// Search order: project > user > builtin
// Returns the first matching template found.
func (l *Loader) Load(name string) (*Template, error) {
	// Normalize name (remove .md extension if present)
	name = strings.TrimSuffix(name, ".md")

	// 1. Check project templates
	if l.projectDir != "" {
		if tmpl, err := l.loadFromDir(l.projectDir, name, SourceProject); err == nil {
			return tmpl, nil
		} else if !isNotExistErr(err) {
			return nil, err
		}
	}

	// 2. Check user templates
	if l.userDir != "" {
		if tmpl, err := l.loadFromDir(l.userDir, name, SourceUser); err == nil {
			return tmpl, nil
		} else if !isNotExistErr(err) {
			return nil, err
		}
	}

	// 3. Check builtin templates
	if tmpl := GetBuiltin(name); tmpl != nil {
		return tmpl, nil
	}

	return nil, &TemplateNotFoundError{Name: name}
}

func projectAnchorForTemplateDir(absDir string) string {
	cur := absDir
	for {
		if filepath.Base(cur) == ".ntm" {
			parent := filepath.Dir(cur)
			if parent != "" && parent != cur {
				return parent
			}
			return ""
		}
		parent := filepath.Dir(cur)
		if parent == cur {
			return ""
		}
		cur = parent
	}
}

func readBoundedTemplateFile(path string) ([]byte, error) {
	info, err := os.Stat(path)
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() {
		return nil, fmt.Errorf("template %s is not a regular file", path)
	}
	if info.Size() > maxTemplateFileBytes {
		return nil, fmt.Errorf("template %s exceeds %d-byte limit", path, maxTemplateFileBytes)
	}
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	data, err := io.ReadAll(io.LimitReader(f, maxTemplateFileBytes+1))
	if err != nil {
		return nil, err
	}
	if int64(len(data)) > maxTemplateFileBytes {
		return nil, fmt.Errorf("template %s exceeds %d-byte limit", path, maxTemplateFileBytes)
	}
	return data, nil
}

func resolveContainedTemplatePath(dir, candidate, label string, confineSymlinks bool) (string, error) {
	absDir, err := filepath.Abs(dir)
	if err != nil {
		return "", err
	}
	absPath, err := filepath.Abs(candidate)
	if err != nil {
		return "", err
	}
	rel, err := filepath.Rel(absDir, absPath)
	if err != nil {
		return "", err
	}
	if rel == "." || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) || filepath.IsAbs(rel) {
		return "", fmt.Errorf("template path traversal attempt: %s", label)
	}

	if _, err := os.Lstat(absPath); err != nil {
		return "", err
	}
	realPath, err := filepath.EvalSymlinks(absPath)
	if err != nil {
		if isNotExistErr(err) {
			return "", fmt.Errorf("dangling template symlink %q cannot be verified: %s", candidate, label)
		}
		return "", err
	}
	if confineSymlinks {
		realDir, err := filepath.EvalSymlinks(absDir)
		if err != nil {
			return "", err
		}
		if anchor := projectAnchorForTemplateDir(absDir); anchor != "" {
			realAnchor, err := filepath.EvalSymlinks(anchor)
			if err != nil {
				return "", err
			}
			dirRel, err := filepath.Rel(realAnchor, realDir)
			if err != nil || dirRel == ".." || strings.HasPrefix(dirRel, ".."+string(filepath.Separator)) || filepath.IsAbs(dirRel) {
				return "", fmt.Errorf("template directory symlink escapes project root: %s", label)
			}
			pathRel, err := filepath.Rel(realAnchor, realPath)
			if err != nil || pathRel == ".." || strings.HasPrefix(pathRel, ".."+string(filepath.Separator)) || filepath.IsAbs(pathRel) {
				return "", fmt.Errorf("template symlink escapes project root: %s", label)
			}
		}
		realRel, err := filepath.Rel(realDir, realPath)
		if err != nil {
			return "", err
		}
		if realRel == "." || realRel == ".." || strings.HasPrefix(realRel, ".."+string(filepath.Separator)) || filepath.IsAbs(realRel) {
			return "", fmt.Errorf("template symlink escapes directory: %s", label)
		}
	}
	info, err := os.Stat(realPath)
	if err != nil {
		return "", err
	}
	if !info.Mode().IsRegular() {
		return "", fmt.Errorf("template %s is not a regular file", label)
	}
	return realPath, nil
}

// loadFromDir attempts to load a template from a directory.
func (l *Loader) loadFromDir(dir, name string, source TemplateSource) (*Template, error) {
	path := filepath.Join(dir, name+".md")
	resolvedPath, err := resolveContainedTemplatePath(dir, path, name, source == SourceProject)
	if err != nil {
		return nil, err
	}

	content, err := readBoundedTemplateFile(resolvedPath)
	if err != nil {
		return nil, err
	}

	tmpl, err := Parse(string(content))
	if err != nil {
		return nil, fmt.Errorf("parsing template %s: %w", path, err)
	}

	// Override name if not set in frontmatter
	if tmpl.Name == "" {
		tmpl.Name = name
	}
	tmpl.Source = source
	tmpl.SourcePath = path

	return tmpl, nil
}

// List returns all available templates.
func (l *Loader) List() ([]*Template, error) {
	seen := make(map[string]bool)
	var templates []*Template

	// 1. Project templates (highest priority)
	if l.projectDir != "" {
		if tmpls, err := l.listFromDir(l.projectDir, SourceProject); err == nil {
			for _, t := range tmpls {
				if !seen[t.Name] {
					seen[t.Name] = true
					templates = append(templates, t)
				}
			}
		} else if !isNotExistErr(err) {
			return nil, err
		}
	}

	// 2. User templates
	if l.userDir != "" {
		if tmpls, err := l.listFromDir(l.userDir, SourceUser); err == nil {
			for _, t := range tmpls {
				if !seen[t.Name] {
					seen[t.Name] = true
					templates = append(templates, t)
				}
			}
		} else if !isNotExistErr(err) {
			return nil, err
		}
	}

	// 3. Builtin templates
	for _, t := range ListBuiltins() {
		if !seen[t.Name] {
			seen[t.Name] = true
			templates = append(templates, t)
		}
	}

	return templates, nil
}

// listFromDir lists all templates in a directory.
func (l *Loader) listFromDir(dir string, source TemplateSource) ([]*Template, error) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil, err
	}

	var templates []*Template
	for _, entry := range entries {
		if entry.IsDir() {
			continue
		}
		if !strings.HasSuffix(entry.Name(), ".md") {
			continue
		}

		name := strings.TrimSuffix(entry.Name(), ".md")
		path := filepath.Join(dir, entry.Name())
		resolvedPath, err := resolveContainedTemplatePath(dir, path, entry.Name(), source == SourceProject)
		if err != nil {
			if isNotExistErr(err) {
				continue
			}
			return nil, err
		}

		content, err := readBoundedTemplateFile(resolvedPath)
		if err != nil {
			return nil, err
		}

		tmpl, err := Parse(string(content))
		if err != nil {
			return nil, fmt.Errorf("parsing template %s: %w", path, err)
		}

		if tmpl.Name == "" {
			tmpl.Name = name
		}
		tmpl.Source = source
		tmpl.SourcePath = path

		templates = append(templates, tmpl)
	}

	return templates, nil
}

// TemplateNotFoundError indicates a template was not found.
type TemplateNotFoundError struct {
	Name string
}

func (e *TemplateNotFoundError) Error() string {
	return "template not found: " + e.Name
}
