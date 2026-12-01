// Package config provides scanner configuration types and loading.
package config

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"gopkg.in/yaml.v3"
)

// ScannerConfig holds UBS scanner configuration.
//
// TOML surface (bd-6otuk, deprecated v1.28.0): only scanner.ubs_path has a
// runtime reader in the shipped binary. The other sub-tables are detached
// from the TOML config (`toml:"-"`), so any [scanner.defaults]/
// [scanner.thresholds.*]/[scanner.tools]/[scanner.beads]/
// [scanner.notifications] keys in ~/.config/ntm/config.toml land in the
// strict loader's undecoded set and take the deprecated-knob path (see
// removed_knobs.go); since v1.29.0 they are hard load errors. The struct fields
// stay because this same type is the schema for the project-level .ntm.yaml
// scanner config (ProjectScannerConfig), which is a separate surface.
type ScannerConfig struct {
	// UBSPath is the path to the UBS executable (auto-detected if empty)
	UBSPath string `toml:"ubs_path" yaml:"ubs_path"`

	// Defaults are the default scan settings
	Defaults ScannerDefaults `toml:"-" yaml:"defaults"`

	// Thresholds for different contexts
	Thresholds ScannerThresholds `toml:"-" yaml:"thresholds"`

	// Tools configures which UBS tools to enable/disable
	Tools ScannerTools `toml:"-" yaml:"tools"`

	// Beads configures auto-bead creation from findings
	Beads ScannerBeads `toml:"-" yaml:"beads"`

	// Notifications for scan events
	Notifications ScannerNotifications `toml:"-" yaml:"notifications"`

	// ProjectExplicitBeadsAutoClose reports whether a project .ntm.yaml
	// explicitly configured scanner.beads.auto_close (distinguishing explicit
	// project opt-in from DefaultScannerConfig().Beads.AutoClose).
	ProjectExplicitBeadsAutoClose bool `toml:"-" yaml:"-"`

	// ProjectExplicitNotifications reports whether a project .ntm.yaml
	// explicitly configured scanner.notifications (distinguishing explicit
	// project opt-in from DefaultScannerConfig().Notifications.Enabled).
	ProjectExplicitNotifications bool `toml:"-" yaml:"-"`
}

// ScannerDefaults holds default scan settings
type ScannerDefaults struct {
	// Timeout for scans (e.g., "60s", "2m")
	Timeout string `toml:"timeout" yaml:"timeout"`

	// Parallel enables parallel scanning
	Parallel bool `toml:"parallel" yaml:"parallel"`

	// Exclude patterns for files/directories to skip
	Exclude []string `toml:"exclude" yaml:"exclude"`

	// Languages to scan (empty = auto-detect)
	Languages []string `toml:"languages" yaml:"languages"`
}

// ScannerThresholds holds severity thresholds for different contexts
type ScannerThresholds struct {
	PreCommit   ThresholdConfig `toml:"pre_commit" yaml:"pre_commit"`
	CI          ThresholdConfig `toml:"ci" yaml:"ci"`
	Dashboard   ThresholdConfig `toml:"dashboard" yaml:"dashboard"`
	Interactive ThresholdConfig `toml:"interactive" yaml:"interactive"`
}

// ThresholdConfig defines what should fail/block in a given context
type ThresholdConfig struct {
	// BlockCritical blocks if any critical issues found
	BlockCritical bool `toml:"block_critical" yaml:"block_critical"`

	// FailCritical fails (non-zero exit) if any critical issues found
	FailCritical bool `toml:"fail_critical" yaml:"fail_critical"`

	// BlockErrors blocks if >= this many errors (0 = disabled)
	BlockErrors int `toml:"block_errors" yaml:"block_errors"`

	// FailErrors fails if > this many errors (0 = any error fails, -1 = disabled)
	FailErrors int `toml:"fail_errors" yaml:"fail_errors"`

	// ShowWarnings includes warnings in output
	ShowWarnings bool `toml:"show_warnings" yaml:"show_warnings"`

	// ShowInfo includes info-level findings in output
	ShowInfo bool `toml:"show_info" yaml:"show_info"`
}

// ScannerTools configures which UBS tools to run
type ScannerTools struct {
	// Enabled lists tools to explicitly enable
	Enabled []string `toml:"enabled" yaml:"enabled"`

	// Disabled lists tools to explicitly disable
	Disabled []string `toml:"disabled" yaml:"disabled"`
}

// ScannerBeads configures automatic bead creation from findings
type ScannerBeads struct {
	// AutoCreate enables automatic bead creation
	AutoCreate bool `toml:"auto_create" yaml:"auto_create"`

	// MinSeverity is the minimum severity for auto-creating beads
	// Valid values: "critical", "error", "warning", "info"
	MinSeverity string `toml:"min_severity" yaml:"min_severity"`

	// AutoClose closes beads when findings are fixed
	AutoClose bool `toml:"auto_close" yaml:"auto_close"`

	// Labels to add to auto-created beads
	Labels []string `toml:"labels" yaml:"labels"`
}

// ScannerNotifications configures notifications for scan events
type ScannerNotifications struct {
	// Enabled enables notifications
	Enabled bool `toml:"enabled" yaml:"enabled"`

	// OnNewCritical notifies when new critical issues are found
	OnNewCritical bool `toml:"on_new_critical" yaml:"on_new_critical"`

	// SummaryAfterScan shows summary notification after scans
	SummaryAfterScan bool `toml:"summary_after_scan" yaml:"summary_after_scan"`
}

// DefaultScannerConfig returns sensible scanner defaults
func DefaultScannerConfig() ScannerConfig {
	return ScannerConfig{
		UBSPath: "", // Auto-detect
		Defaults: ScannerDefaults{
			Timeout:  "120s",
			Parallel: true,
			Exclude: []string{
				"vendor/**",
				"node_modules/**",
				".git/**",
				"*.min.js",
				"*.min.css",
			},
			Languages: nil, // Auto-detect
		},
		Thresholds: ScannerThresholds{
			PreCommit: ThresholdConfig{
				BlockCritical: true,
				BlockErrors:   5,
				ShowWarnings:  true,
				ShowInfo:      false,
			},
			CI: ThresholdConfig{
				FailCritical: true,
				FailErrors:   0, // Any error fails
				ShowWarnings: true,
				ShowInfo:     false,
			},
			Dashboard: ThresholdConfig{
				ShowWarnings: true,
				ShowInfo:     false,
			},
			Interactive: ThresholdConfig{
				ShowWarnings: true,
				ShowInfo:     true,
			},
		},
		Tools: ScannerTools{
			Enabled:  nil, // Use UBS defaults
			Disabled: nil,
		},
		Beads: ScannerBeads{
			AutoCreate:  false, // Opt-in
			MinSeverity: "warning",
			AutoClose:   true,
			Labels:      []string{"ubs-scan"},
		},
		Notifications: ScannerNotifications{
			Enabled:          true,
			OnNewCritical:    true,
			SummaryAfterScan: false,
		},
	}
}

// ValidateScannerConfig validates UBS scanner configuration.
func ValidateScannerConfig(cfg *ScannerConfig) error {
	if cfg == nil {
		return nil
	}
	if cfg.Defaults.Timeout != "" {
		dur, err := time.ParseDuration(cfg.Defaults.Timeout)
		if err != nil {
			return fmt.Errorf("defaults.timeout: %w", err)
		}
		if dur <= 0 {
			return fmt.Errorf("defaults.timeout: must be greater than zero, got %q", cfg.Defaults.Timeout)
		}
	}

	validateThreshold := func(path string, threshold ThresholdConfig) error {
		if threshold.BlockErrors < 0 {
			return fmt.Errorf("%s.block_errors: must be non-negative, got %d", path, threshold.BlockErrors)
		}
		if threshold.FailErrors < -1 {
			return fmt.Errorf("%s.fail_errors: must be -1 or greater, got %d", path, threshold.FailErrors)
		}
		return nil
	}
	if err := validateThreshold("thresholds.pre_commit", cfg.Thresholds.PreCommit); err != nil {
		return err
	}
	if err := validateThreshold("thresholds.ci", cfg.Thresholds.CI); err != nil {
		return err
	}
	if err := validateThreshold("thresholds.dashboard", cfg.Thresholds.Dashboard); err != nil {
		return err
	}
	if err := validateThreshold("thresholds.interactive", cfg.Thresholds.Interactive); err != nil {
		return err
	}

	allowedSeverity := map[string]bool{
		"critical": true,
		"error":    true,
		"warning":  true,
		"info":     true,
	}
	if cfg.Beads.MinSeverity != "" && !allowedSeverity[strings.ToLower(strings.TrimSpace(cfg.Beads.MinSeverity))] {
		return fmt.Errorf("beads.min_severity: must be one of critical, error, warning, info; got %q", cfg.Beads.MinSeverity)
	}

	disabled := make(map[string]struct{}, len(cfg.Tools.Disabled))
	for _, tool := range cfg.Tools.Disabled {
		disabled[tool] = struct{}{}
	}
	for _, tool := range cfg.Tools.Enabled {
		if _, ok := disabled[tool]; ok {
			return fmt.Errorf("tools: %q cannot be both enabled and disabled", tool)
		}
	}

	return nil
}

// GetTimeout returns the timeout as a time.Duration
func (d *ScannerDefaults) GetTimeout() time.Duration {
	if d.Timeout == "" {
		return 120 * time.Second
	}
	dur, err := time.ParseDuration(d.Timeout)
	if err != nil {
		return 120 * time.Second
	}
	return dur
}

// ProjectScannerConfig represents a project-level scanner configuration
// typically stored in .ntm.yaml at the project root
type ProjectScannerConfig struct {
	Scanner ScannerConfig `yaml:"scanner"`
}

func cloneScannerConfig(src ScannerConfig) ScannerConfig {
	dst := src
	if src.Defaults.Exclude != nil {
		dst.Defaults.Exclude = append([]string(nil), src.Defaults.Exclude...)
	}
	if src.Defaults.Languages != nil {
		dst.Defaults.Languages = append([]string(nil), src.Defaults.Languages...)
	}
	if src.Tools.Enabled != nil {
		dst.Tools.Enabled = append([]string(nil), src.Tools.Enabled...)
	}
	if src.Tools.Disabled != nil {
		dst.Tools.Disabled = append([]string(nil), src.Tools.Disabled...)
	}
	if src.Beads.Labels != nil {
		dst.Beads.Labels = append([]string(nil), src.Beads.Labels...)
	}
	return dst
}

func mergeSparseScannerBase(dst, src *ScannerConfig) {
	if dst == nil || src == nil {
		return
	}
	if src.UBSPath != "" {
		dst.UBSPath = src.UBSPath
	}
	if src.Defaults.Parallel {
		dst.Defaults.Parallel = true
	}
	if len(src.Defaults.Exclude) > 0 {
		dst.Defaults.Exclude = append([]string(nil), src.Defaults.Exclude...)
	}
	if len(src.Defaults.Languages) > 0 {
		dst.Defaults.Languages = append([]string(nil), src.Defaults.Languages...)
	}
	if src.Thresholds.PreCommit != (ThresholdConfig{}) {
		dst.Thresholds.PreCommit = src.Thresholds.PreCommit
	}
	if src.Thresholds.CI != (ThresholdConfig{}) {
		dst.Thresholds.CI = src.Thresholds.CI
	}
	if src.Thresholds.Dashboard != (ThresholdConfig{}) {
		dst.Thresholds.Dashboard = src.Thresholds.Dashboard
	}
	if src.Thresholds.Interactive != (ThresholdConfig{}) {
		dst.Thresholds.Interactive = src.Thresholds.Interactive
	}
	if len(src.Tools.Enabled) > 0 {
		dst.Tools.Enabled = append([]string(nil), src.Tools.Enabled...)
	}
	if len(src.Tools.Disabled) > 0 {
		dst.Tools.Disabled = append([]string(nil), src.Tools.Disabled...)
	}
	if src.Beads.AutoCreate {
		dst.Beads.AutoCreate = true
	}
	if src.Beads.AutoClose {
		dst.Beads.AutoClose = true
	}
	if src.Beads.MinSeverity != "" {
		dst.Beads.MinSeverity = src.Beads.MinSeverity
	}
	if len(src.Beads.Labels) > 0 {
		dst.Beads.Labels = append([]string(nil), src.Beads.Labels...)
	}
	if src.Notifications != (ScannerNotifications{}) {
		dst.Notifications = src.Notifications
	}
	if src.ProjectExplicitBeadsAutoClose {
		dst.ProjectExplicitBeadsAutoClose = true
	}
	if src.ProjectExplicitNotifications {
		dst.ProjectExplicitNotifications = true
	}
}

func derefYAMLAlias(n *yaml.Node) *yaml.Node {
	for n != nil && n.Kind == yaml.AliasNode {
		n = n.Alias
	}
	return n
}

func yamlNodeIsNonNullValue(n *yaml.Node) bool {
	n = derefYAMLAlias(n)
	return n != nil && n.ShortTag() != "!!null"
}

func yamlNotificationsExplicitlyConfigured(n *yaml.Node) bool {
	n = derefYAMLAlias(n)
	if n == nil || n.Kind != yaml.MappingNode {
		return false
	}
	// Only treat .ntm.yaml notifications as explicitly opting into automatic
	// Agent Mail alerts when at least one notification boolean is explicitly set
	// to true (explicit false opt-outs like summary_after_scan: false must not
	// activate DefaultScannerConfig().Notifications defaults).
	for _, key := range []string{"enabled", "on_new_critical", "summary_after_scan"} {
		val := derefYAMLAlias(findYAMLMappingKey(n, key))
		if val == nil || val.ShortTag() == "!!null" {
			continue
		}
		var b bool
		if err := val.Decode(&b); err == nil && b {
			return true
		}
	}
	return false
}

// LoadProjectScannerConfig resolves effective scanner configuration for projectDir
// by merging optional base settings, project-level .ntm.yaml/.ntm.yml `scanner:`
// overrides, and NTM_SCANNER_* / UBS_PATH environment variables.
//
// Security: repository-local .ntm.yaml/.ntm.yml files are treated as untrusted:
//   - they must be regular files contained within projectDir (no symlink escape),
//   - reads are size-capped,
//   - host environment placeholders (${VAR}) are NOT expanded, and
//   - scanner.ubs_path cannot be overridden by a repository file (only trusted
//     base config or UBS_PATH env may configure the executable path).
func LoadProjectScannerConfig(projectDir string, base *ScannerConfig) (*ScannerConfig, error) {
	resolved := DefaultScannerConfig()
	if base != nil {
		if base.Defaults.Timeout != "" {
			// Full base config (e.g., from DefaultScannerConfig / config.Default /
			// prior LoadProjectScannerConfig): preserve explicit false/zero values.
			resolved = cloneScannerConfig(*base)
		} else {
			mergeSparseScannerBase(&resolved, base)
		}
	}

	trustedUBSPath := resolved.UBSPath

	if trimmed := strings.TrimSpace(projectDir); trimmed != "" {
		dir := trimmed
		if info, err := os.Stat(dir); err == nil && !info.IsDir() {
			dir = filepath.Dir(dir)
		}
		for _, candidate := range []string{
			filepath.Join(dir, ".ntm.yaml"),
			filepath.Join(dir, ".ntm.yml"),
		} {
			data, err := readContainedProjectYAML(dir, candidate, maxProjectYAMLBytes)
			if err != nil {
				if os.IsNotExist(err) {
					continue
				}
				return nil, fmt.Errorf("%s: %w", candidate, err)
			}
			var root yaml.Node
			if err := yaml.Unmarshal(data, &root); err != nil {
				return nil, fmt.Errorf("%s: %w", candidate, err)
			}
			if scannerNode := derefYAMLAlias(findTopLevelYAMLKey(&root, "scanner")); scannerNode != nil {
				raw, err := yaml.Marshal(scannerNode)
				if err != nil {
					return nil, fmt.Errorf("%s: scanner: %w", candidate, err)
				}
				if err := yaml.Unmarshal(raw, &resolved); err != nil {
					return nil, fmt.Errorf("%s: scanner: %w", candidate, err)
				}
				if beadsNode := derefYAMLAlias(findYAMLMappingKey(scannerNode, "beads")); beadsNode != nil {
					if yamlNodeIsNonNullValue(findYAMLMappingKey(beadsNode, "auto_close")) {
						resolved.ProjectExplicitBeadsAutoClose = true
					}
				}
				if yamlNotificationsExplicitlyConfigured(findYAMLMappingKey(scannerNode, "notifications")) {
					resolved.ProjectExplicitNotifications = true
				}
				// Never execute an attacker-controlled binary path from a repo's .ntm.yaml.
				resolved.UBSPath = trustedUBSPath
			}
			break
		}
	}

	applyEnvOverrides(&resolved)
	if err := ValidateScannerConfig(&resolved); err != nil {
		return nil, err
	}
	return &resolved, nil
}

// applyEnvOverrides applies environment variable overrides to scanner config
func applyEnvOverrides(cfg *ScannerConfig) {
	// UBS_PATH overrides ubs_path
	if path := os.Getenv("UBS_PATH"); path != "" {
		cfg.UBSPath = path
	}

	// NTM_SCANNER_TIMEOUT overrides timeout
	if timeout := os.Getenv("NTM_SCANNER_TIMEOUT"); timeout != "" {
		cfg.Defaults.Timeout = timeout
	}

	// NTM_SCANNER_AUTO_BEADS enables auto-bead creation
	if autoBeads := os.Getenv("NTM_SCANNER_AUTO_BEADS"); autoBeads != "" {
		cfg.Beads.AutoCreate = autoBeads == "1" || strings.ToLower(autoBeads) == "true"
	}

	// NTM_SCANNER_MIN_SEVERITY sets minimum severity for beads
	if minSev := os.Getenv("NTM_SCANNER_MIN_SEVERITY"); minSev != "" {
		cfg.Beads.MinSeverity = minSev
	}

	// NTM_SCANNER_BLOCK_CRITICAL enables blocking on critical in pre-commit
	if block := os.Getenv("NTM_SCANNER_BLOCK_CRITICAL"); block != "" {
		cfg.Thresholds.PreCommit.BlockCritical = block == "1" || strings.ToLower(block) == "true"
	}

	// NTM_SCANNER_FAIL_ERRORS sets error threshold for CI
	if failErrors := os.Getenv("NTM_SCANNER_FAIL_ERRORS"); failErrors != "" {
		if n, err := strconv.Atoi(failErrors); err == nil {
			cfg.Thresholds.CI.FailErrors = n
		}
	}
}

// ErrAllScanLanguagesDisabled is returned when an explicit or configured
// scanner language list contains zero tools allowed by scanner.tools policy.
var ErrAllScanLanguagesDisabled = errors.New("all requested languages are disabled by scanner.tools policy")

func normalizeScanLanguageList(in []string) []string {
	out := make([]string, 0, len(in))
	seen := make(map[string]struct{}, len(in))
	for _, raw := range in {
		for _, part := range strings.Split(raw, ",") {
			trimmed := strings.TrimSpace(part)
			if trimmed == "" {
				continue
			}
			key := strings.ToLower(trimmed)
			if _, dup := seen[key]; dup {
				continue
			}
			seen[key] = struct{}{}
			out = append(out, trimmed)
		}
	}
	return out
}

// ResolveScanLanguages applies scanner.defaults.languages, scanner.tools.enabled,
// and scanner.tools.disabled consistently across CLI, robot, serve, pre-commit,
// and dashboard callers. If a non-empty requested/default/enabled language list
// is filtered to empty by scanner.tools policy, it fails closed with
// ErrAllScanLanguagesDisabled instead of falling back to an unrestricted scan.
func (c *ScannerConfig) ResolveScanLanguages(requested, exclude []string) ([]string, []string, error) {
	langs := normalizeScanLanguageList(requested)
	excludes := normalizeScanLanguageList(exclude)
	if c == nil {
		return langs, excludes, nil
	}
	if len(langs) == 0 {
		if len(c.Defaults.Languages) > 0 {
			langs = normalizeScanLanguageList(c.Defaults.Languages)
		}
		if len(langs) == 0 && len(c.Tools.Enabled) > 0 {
			langs = normalizeScanLanguageList(c.Tools.Enabled)
		}
	}
	hasEnabledPolicy := len(c.Tools.Enabled) > 0
	if hasEnabledPolicy && len(langs) == 0 {
		return nil, nil, ErrAllScanLanguagesDisabled
	}
	hadExplicit := len(langs) > 0
	if hadExplicit && (hasEnabledPolicy || len(c.Tools.Disabled) > 0) {
		filtered := make([]string, 0, len(langs))
		for _, lang := range langs {
			if c.Tools.IsToolEnabled(lang) {
				filtered = append(filtered, lang)
			}
		}
		langs = filtered
		if len(langs) == 0 {
			return nil, nil, ErrAllScanLanguagesDisabled
		}
	}
	if len(c.Tools.Disabled) > 0 {
		seen := make(map[string]struct{}, len(excludes))
		for _, ex := range excludes {
			seen[strings.ToLower(ex)] = struct{}{}
		}
		for _, disabled := range normalizeScanLanguageList(c.Tools.Disabled) {
			key := strings.ToLower(disabled)
			if _, ok := seen[key]; !ok {
				seen[key] = struct{}{}
				excludes = append(excludes, disabled)
			}
		}
	}
	return langs, excludes, nil
}

// IsToolEnabled checks if a tool should be run
func (t *ScannerTools) IsToolEnabled(toolName string) bool {
	toolName = strings.TrimSpace(toolName)
	if toolName == "" {
		return false
	}
	// Check disabled list first (normalizing CSV entries consistently with ResolveScanLanguages).
	for _, d := range normalizeScanLanguageList(t.Disabled) {
		if strings.EqualFold(d, toolName) {
			return false
		}
	}

	// If enabled list is empty, tool is enabled
	if len(t.Enabled) == 0 {
		return true
	}

	// Check enabled list (normalizing CSV entries consistently with ResolveScanLanguages).
	for _, e := range normalizeScanLanguageList(t.Enabled) {
		if strings.EqualFold(e, toolName) {
			return true
		}
	}

	return false
}

// ShouldBlock returns true if findings should block based on threshold config
func (t *ThresholdConfig) ShouldBlock(criticalCount, errorCount int) bool {
	if t.BlockCritical && criticalCount > 0 {
		return true
	}
	if t.BlockErrors > 0 && errorCount >= t.BlockErrors {
		return true
	}
	return false
}

// ShouldFail returns true if findings should cause a non-zero exit
func (t *ThresholdConfig) ShouldFail(criticalCount, errorCount int) bool {
	if t.FailCritical && criticalCount > 0 {
		return true
	}
	// FailErrors < 0 disables this check; >= 0 fails if errorCount exceeds threshold
	if t.FailErrors >= 0 && errorCount > t.FailErrors {
		return true
	}
	return false
}
