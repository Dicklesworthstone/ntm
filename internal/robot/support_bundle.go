// Package robot provides machine-readable output for AI agents and automation.
package robot

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/BurntSushi/toml"

	"github.com/Dicklesworthstone/ntm/internal/bundle"
	"github.com/Dicklesworthstone/ntm/internal/config"
	"github.com/Dicklesworthstone/ntm/internal/encryption"
	"github.com/Dicklesworthstone/ntm/internal/privacy"
	"github.com/Dicklesworthstone/ntm/internal/redaction"
	"github.com/Dicklesworthstone/ntm/internal/tmux"
	"github.com/Dicklesworthstone/ntm/internal/util"
)

// SupportBundleOptions configures support bundle generation.
type SupportBundleOptions struct {
	// Session is the target session name (optional).
	Session string

	// OutputPath is the destination file path (auto-generated if empty).
	OutputPath string

	// Format is the archive format: "zip" or "tar.gz".
	Format string

	// Since filters content to entries after this duration (e.g., "1h", "24h").
	Since string

	// Lines limits scrollback capture per pane (0 = unlimited).
	Lines int

	// MaxSizeMB is the maximum bundle size in MB (0 = unlimited).
	MaxSizeMB int

	// RedactMode is the redaction mode: "off", "warn", "redact", "block".
	RedactMode string

	// NoRedact disables redaction entirely.
	NoRedact bool

	// AllSessions includes all sessions when no session specified.
	AllSessions bool

	// AllowPersist overrides privacy mode to include private content.
	AllowPersist bool

	// NTMVersion is the version string to include in the manifest.
	NTMVersion string

	// Encryption applies the operator-selected encryption policy. Robot and
	// HTTP exports do not permit a plaintext downgrade of an enabled policy.
	Encryption *config.EncryptionConfig

	// RedactionConfig supplies optional base redaction rules (ExtraPatterns,
	// Allowlist, DisabledCategories, and default Mode) before applying
	// RedactMode/NoRedact overrides.
	RedactionConfig *redaction.Config

	// ConfigPath is the global config file the caller loaded (--config,
	// NTM_CONFIG, or the XDG default). Empty means config.DefaultPath().
	ConfigPath string

	// ProjectDir is where the caller looked up its project config overlay
	// (.ntm/config.toml in it or an ancestor). Empty means the working
	// directory.
	ProjectDir string
}

// SupportBundleOutput represents the output for --robot-support-bundle.
type SupportBundleOutput struct {
	RobotResponse
	Path              string                  `json:"path,omitempty"`
	Format            string                  `json:"format,omitempty"`
	FileCount         int                     `json:"file_count,omitempty"`
	TotalSize         int64                   `json:"total_size,omitempty"`
	RedactionSummary  *BundleRedactionSummary `json:"redaction_summary,omitempty"`
	Errors            []string                `json:"errors,omitempty"`
	Warnings          []string                `json:"warnings,omitempty"`
	PrivacyMode       bool                    `json:"privacy_mode"`
	PrivacySessions   []string                `json:"privacy_sessions,omitempty"`
	ContentSuppressed bool                    `json:"content_suppressed"`
	Encrypted         bool                    `json:"encrypted"`
}

// BundleRedactionSummary provides aggregate redaction statistics for the bundle.
type BundleRedactionSummary struct {
	Mode           string         `json:"mode"`
	TotalFindings  int            `json:"total_findings"`
	FilesScanned   int            `json:"files_scanned"`
	FilesRedacted  int            `json:"files_redacted"`
	CategoryCounts map[string]int `json:"category_counts,omitempty"`
}

// GenerateSupportBundle creates a support bundle and returns structured output.
func GenerateSupportBundle(opts SupportBundleOptions) (*SupportBundleOutput, error) {
	output := &SupportBundleOutput{
		RobotResponse:   NewRobotResponse(true),
		Errors:          []string{},
		Warnings:        []string{},
		PrivacySessions: []string{},
	}

	// Determine format. Do not silently substitute ZIP for an unsupported
	// explicit value: callers use the extension and archive type downstream.
	var format bundle.Format
	switch opts.Format {
	case "", "zip":
		format = bundle.FormatZip
	case "tar.gz", "tgz":
		format = bundle.FormatTarGz
	default:
		output.RobotResponse = NewErrorResponse(
			nil,
			ErrCodeInvalidFlag,
			"Invalid --bundle-format: use zip, tar.gz, or tgz",
		)
		return output, nil
	}
	output.Format = string(format)
	var encryptKey []byte
	if opts.Encryption != nil && opts.Encryption.Enabled {
		enc := *opts.Encryption
		if err := config.ValidateEncryptionConfig(&enc); err != nil {
			output.RobotResponse = NewErrorResponse(err, ErrCodeInternalError, "Invalid support bundle encryption policy")
			return output, nil
		}
		var err error
		encryptKey, err = encryption.ResolveKey(encryption.KeyConfig{
			KeySource: enc.KeySource, KeyEnv: enc.KeyEnv,
			KeyFile: util.ExpandPath(enc.KeyFile), KeyCommand: enc.KeyCommand,
			KeyFormat: enc.KeyFormat, ActiveKeyID: enc.ActiveKeyID, Keyring: enc.Keyring,
		})
		if err != nil {
			output.RobotResponse = NewErrorResponse(err, ErrCodeInternalError, "Configure a valid key; support bundle encryption is required")
			return output, nil
		}
	}

	// Determine output path
	outputPath := opts.OutputPath
	if outputPath == "" {
		outputPath = bundle.SuggestOutputPath(opts.Session, format)
	}
	if encryptKey != nil && !strings.HasSuffix(outputPath, ".enc") {
		outputPath += ".enc"
	}

	// Parse since duration
	var sinceTime *time.Time
	if opts.Since != "" {
		duration, err := time.ParseDuration(opts.Since)
		if err != nil {
			output.RobotResponse = NewErrorResponse(
				err,
				ErrCodeInvalidFlag,
				"Invalid --bundle-since duration format (use e.g., 1h, 24h)",
			)
			return output, nil
		}
		t := time.Now().Add(-duration)
		sinceTime = &t
	}

	// Determine redaction mode and rules
	redactConfig := redaction.DefaultConfig()
	if opts.RedactionConfig != nil {
		redactConfig = *opts.RedactionConfig
		if len(opts.RedactionConfig.ExtraPatterns) > 0 {
			redactConfig.ExtraPatterns = make(map[redaction.Category][]string, len(opts.RedactionConfig.ExtraPatterns))
			for cat, pats := range opts.RedactionConfig.ExtraPatterns {
				redactConfig.ExtraPatterns[cat] = append([]string(nil), pats...)
			}
		}
		if len(opts.RedactionConfig.Allowlist) > 0 {
			redactConfig.Allowlist = append([]string(nil), opts.RedactionConfig.Allowlist...)
		}
		if len(opts.RedactionConfig.DisabledCategories) > 0 {
			redactConfig.DisabledCategories = append([]redaction.Category(nil), opts.RedactionConfig.DisabledCategories...)
		}
	}
	if opts.NoRedact {
		redactConfig.Mode = redaction.ModeOff
	} else {
		switch opts.RedactMode {
		case "warn":
			redactConfig.Mode = redaction.ModeWarn
		case "redact":
			redactConfig.Mode = redaction.ModeRedact
		case "":
			if redactConfig.Mode == "" {
				redactConfig.Mode = redaction.ModeRedact
			}
		case "block":
			redactConfig.Mode = redaction.ModeBlock
		case "off":
			redactConfig.Mode = redaction.ModeOff
		default:
			output.RobotResponse = NewErrorResponse(
				fmt.Errorf("invalid redact mode %q", opts.RedactMode),
				ErrCodeInvalidFlag,
				"Invalid --bundle-redact mode: use warn, redact, block, or off",
			)
			return output, nil
		}
	}

	// Create generator config
	genConfig := bundle.GeneratorConfig{
		Session:         opts.Session,
		OutputPath:      outputPath,
		Format:          format,
		NTMVersion:      opts.NTMVersion,
		Since:           sinceTime,
		Lines:           opts.Lines,
		MaxSizeBytes:    int64(opts.MaxSizeMB) * 1024 * 1024,
		RedactionConfig: redactConfig,
		EncryptKey:      encryptKey,
	}
	if opts.Encryption != nil {
		genConfig.Encryption = &bundle.EncryptionConfig{
			Enabled:    opts.Encryption.Enabled,
			EncryptKey: encryptKey,
		}
	}

	// Create generator and collect content
	gen := bundle.NewGenerator(genConfig)

	// Track privacy mode status
	var privacySessions []string
	var contentSuppressed bool

	// Collect session data
	if opts.Session != "" {
		suppressed, err := collectSessionDataWithPrivacy(gen, opts.Session, opts.Lines, opts.AllowPersist)
		if err != nil {
			output.Errors = append(output.Errors, err.Error())
		}
		if suppressed {
			contentSuppressed = true
			privacySessions = append(privacySessions, opts.Session)
		}
	} else if opts.AllSessions {
		sessions, err := tmux.ListSessions()
		if err == nil {
			for _, s := range sessions {
				suppressed, err := collectSessionDataWithPrivacy(gen, s.Name, opts.Lines, opts.AllowPersist)
				if err != nil {
					// Record error but continue
					gen.AddFile(
						"errors/"+s.Name+".txt",
						[]byte("Error collecting session data: "+err.Error()),
						bundle.ContentTypeLogs,
						time.Now(),
					)
				}
				if suppressed {
					contentSuppressed = true
					privacySessions = append(privacySessions, s.Name)
				}
			}
		}
	}

	// Collect the config files the caller loaded
	if err := collectConfigFiles(gen, opts.ConfigPath, opts.ProjectDir); err != nil {
		// Non-fatal
		gen.AddFile(
			"errors/config.txt",
			[]byte("Error collecting config: "+err.Error()),
			bundle.ContentTypeLogs,
			time.Now(),
		)
	}

	// Generate the bundle
	result, err := gen.Generate()
	if err != nil {
		output.RobotResponse = NewErrorResponse(
			err,
			ErrCodeInternalError,
			"Failed to generate support bundle",
		)
		return output, nil
	}

	// Populate output
	output.Path = result.Path
	output.FileCount = result.FileCount
	output.TotalSize = result.TotalSize
	output.Encrypted = result.Encrypted
	output.Errors = result.Errors
	output.Warnings = result.Warnings
	output.PrivacyMode = contentSuppressed
	output.PrivacySessions = privacySessions
	output.ContentSuppressed = contentSuppressed

	if result.RedactionSummary != nil {
		output.RedactionSummary = &BundleRedactionSummary{
			Mode:           result.RedactionSummary.Mode,
			TotalFindings:  result.RedactionSummary.TotalFindings,
			FilesScanned:   result.RedactionSummary.FilesScanned,
			FilesRedacted:  result.RedactionSummary.FilesRedacted,
			CategoryCounts: result.RedactionSummary.CategoryCounts,
		}
	}

	return output, nil
}

// PrintSupportBundle generates a support bundle and outputs as JSON.
func PrintSupportBundle(opts SupportBundleOptions) error {
	output, err := GenerateSupportBundle(opts)
	if err != nil {
		return err
	}
	return encodeTerminalRobotOutput(output, output.RobotResponse, "robot support bundle failed")
}

// GenerateSupportBundleArchive generates a support bundle into an ephemeral
// temporary archive file, reads up to maxBytes of the resulting archive into
// memory, and removes the temporary file before returning.
func GenerateSupportBundleArchive(opts SupportBundleOptions, maxBytes int64) (*SupportBundleOutput, []byte, error) {
	tempPattern := "ntm-support-bundle-*.zip"
	if opts.Format == string(bundle.FormatTarGz) || opts.Format == "tgz" {
		tempPattern = "ntm-support-bundle-*.tar.gz"
	}
	if opts.Encryption != nil && opts.Encryption.Enabled {
		tempPattern += ".enc"
	}

	tmpFile, err := os.CreateTemp("", tempPattern)
	if err != nil {
		return nil, nil, fmt.Errorf("create temp bundle file: %w", err)
	}
	tmpPath := tmpFile.Name()
	if err := tmpFile.Close(); err != nil {
		_ = os.Remove(tmpPath)
		return nil, nil, fmt.Errorf("prepare temp bundle file: %w", err)
	}
	defer func() {
		if rmErr := os.Remove(tmpPath); rmErr != nil && !errors.Is(rmErr, os.ErrNotExist) {
			_ = rmErr
		}
	}()

	opts.OutputPath = tmpPath
	out, err := GenerateSupportBundle(opts)
	if err != nil || out == nil || !out.Success {
		return out, nil, err
	}

	f, err := os.Open(tmpPath)
	if err != nil {
		return out, nil, fmt.Errorf("open generated bundle: %w", err)
	}
	var reader io.Reader = f
	if maxBytes > 0 {
		reader = io.LimitReader(f, maxBytes+1)
	}
	archiveBytes, readErr := io.ReadAll(reader)
	closeErr := f.Close()
	if readErr != nil {
		return out, nil, fmt.Errorf("read generated bundle: %w", readErr)
	}
	if closeErr != nil {
		return out, nil, fmt.Errorf("close generated bundle: %w", closeErr)
	}
	return out, archiveBytes, nil
}

// collectSessionDataWithPrivacy adds session data to the bundle, respecting privacy mode.
// Returns true if content was suppressed due to privacy mode.
func collectSessionDataWithPrivacy(gen *bundle.Generator, session string, lines int, allowPersist bool) (bool, error) {
	if !tmux.SessionExists(session) {
		return false, nil // Session doesn't exist, skip silently
	}

	// Check privacy mode for this session. Use CanPersist(OpScrollback) so
	// granular privacy config (disable_scrollback_capture=false) and explicit
	// per-session --allow-persist overrides are honored consistently.
	privacyMgr := privacy.GetDefaultManager()
	privacyEnabled := privacyMgr.IsPrivacyEnabled(session)
	scrollbackBlocked := privacyMgr.CanPersist(session, privacy.OpScrollback) != nil
	contentSuppressed := false

	// Get panes
	panes, err := tmux.GetPanes(session)
	if err != nil {
		return false, err
	}

	// Add session metadata (safe to include even in privacy mode)
	privacyStatus := "disabled"
	if privacyEnabled {
		privacyStatus = "enabled"
	}
	metadata := fmt.Sprintf("Session: %s\nPanes: %d\nCaptured: %s\nPrivacy Mode: %s\n",
		session, len(panes), time.Now().Format(time.RFC3339), privacyStatus)

	if err := gen.AddFile(
		fmt.Sprintf("sessions/%s/metadata.txt", session),
		[]byte(metadata),
		bundle.ContentTypeMetadata,
		time.Now(),
	); err != nil {
		return false, err
	}

	// If scrollback persistence is blocked by privacy mode and no override, skip capture
	if scrollbackBlocked && !allowPersist {
		contentSuppressed = true
		suppressedMsg := fmt.Sprintf(`Scrollback content suppressed due to privacy mode.

Session: %s
Privacy Mode: enabled
Time: %s

To include private content, use: ntm --robot-support-bundle=%s --allow-secret
`, session, time.Now().Format(time.RFC3339), session)
		gen.AddFile(
			fmt.Sprintf("sessions/%s/PRIVACY_SUPPRESSED.txt", session),
			[]byte(suppressedMsg),
			bundle.ContentTypeMetadata,
			time.Now(),
		)
		return contentSuppressed, nil
	}

	// Capture scrollback for each pane using a collision-free, sanitized filename
	// that disambiguates multi-window panes and duplicate titles while preserving
	// readable titles that contain ':' or path separators (e.g. user@host:~/repo).
	for _, pane := range panes {
		target := pane.ID
		paneFile := bundlePaneFilename(pane)
		content, err := tmux.CapturePaneOutput(target, lines)
		if err != nil {
			// Record error and continue
			_ = gen.AddFile(
				fmt.Sprintf("sessions/%s/errors/%s.txt", session, paneFile),
				[]byte(fmt.Sprintf("Error capturing pane %s: %v", pane.Ref().StableKey(), err)),
				bundle.ContentTypeLogs,
				time.Now(),
			)
			continue
		}

		if err := gen.AddScrollback(
			fmt.Sprintf("sessions/%s/%s", session, paneFile),
			content,
			lines,
		); err != nil {
			// Continue even if one pane fails
			continue
		}
	}

	return contentSuppressed, nil
}

func sanitizeBundleSegment(raw string) string {
	var b strings.Builder
	prevUnderscore := false
	for i := 0; i < len(raw); i++ {
		c := raw[i]
		if (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') || c == '-' || c == '_' || c == '.' {
			b.WriteByte(c)
			prevUnderscore = false
		} else if !prevUnderscore {
			b.WriteByte('_')
			prevUnderscore = true
		}
	}
	cleaned := strings.Trim(b.String(), "._")
	for strings.Contains(cleaned, "..") {
		cleaned = strings.ReplaceAll(cleaned, "..", "_")
	}
	cleaned = strings.Trim(cleaned, "._")
	if len(cleaned) > 64 {
		cleaned = strings.TrimRight(cleaned[:64], "._")
	}
	return cleaned
}

func bundlePaneFilename(pane tmux.Pane) string {
	parts := []string{fmt.Sprintf("w%d_p%d", pane.WindowIndex, pane.Index)}
	if idPart := sanitizeBundleSegment(strings.TrimPrefix(strings.TrimSpace(pane.ID), "%")); idPart != "" {
		parts = append(parts, "id"+idPart)
	}
	if titlePart := sanitizeBundleSegment(pane.Title); titlePart != "" {
		parts = append(parts, titlePart)
	}
	return strings.Join(parts, "_")
}

// collectConfigFiles adds the config files ntm loaded to the bundle, the way
// config.LoadMerged finds them: the global config at configPath (empty means
// config.DefaultPath(), which honors NTM_CONFIG and XDG_CONFIG_HOME) as
// config/config.toml, and the project overlay found from projectDir (empty
// means the working directory) as config/project.toml. A file that does not
// exist was not loaded and is skipped.
func collectConfigFiles(gen *bundle.Generator, configPath, projectDir string) error {
	if strings.TrimSpace(configPath) == "" {
		configPath = config.DefaultPath()
	}
	var errs []error
	if err := addBundleConfigFile(gen, "config/config.toml", configPath); err != nil {
		errs = append(errs, err)
	}

	if strings.TrimSpace(projectDir) == "" {
		wd, err := os.Getwd()
		if err != nil {
			return errors.Join(append(errs, fmt.Errorf("locate project config: %w", err))...)
		}
		projectDir = wd
	}
	overlayDir, _, err := config.FindProjectConfig(projectDir)
	switch {
	case err != nil && overlayDir != "":
		// ntm skipped this overlay with a warning; it was not loaded.
		errs = append(errs, fmt.Errorf("project config %s was not loaded: %w", filepath.Join(overlayDir, ".ntm", "config.toml"), err))
	case err != nil:
		errs = append(errs, fmt.Errorf("locate project config: %w", err))
	case overlayDir != "":
		if err := addBundleConfigFile(gen, "config/project.toml", filepath.Join(overlayDir, ".ntm", "config.toml")); err != nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

// addBundleConfigFile adds one TOML config file as archivePath. Encryption
// credentials are not diagnostic content and are dropped even when general
// secret redaction is disabled; everything else is redacted with the bundle.
func addBundleConfigFile(gen *bundle.Generator, archivePath, path string) error {
	data, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("read %s: %w", path, err)
	}
	var values map[string]any
	if _, err := toml.Decode(string(data), &values); err != nil {
		return fmt.Errorf("cannot safely export invalid config %s", path)
	}
	if enc, ok := values["encryption"].(map[string]any); ok {
		delete(enc, "keyring")
		delete(enc, "key_command")
	}
	var sanitized bytes.Buffer
	if err := toml.NewEncoder(&sanitized).Encode(values); err != nil {
		return fmt.Errorf("cannot encode sanitized config %s", path)
	}
	return gen.AddFile(archivePath, sanitized.Bytes(), bundle.ContentTypeConfig, time.Now())
}
