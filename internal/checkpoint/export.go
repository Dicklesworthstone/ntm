package checkpoint

import (
	"archive/tar"
	"archive/zip"
	"bytes"
	"compress/gzip"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/Dicklesworthstone/ntm/internal/encryption"
	"github.com/Dicklesworthstone/ntm/internal/privacy"
	"github.com/Dicklesworthstone/ntm/internal/redaction"
)

// ExportFormat specifies the archive format for export.
type ExportFormat string

const (
	FormatTarGz ExportFormat = "tar.gz"
	FormatZip   ExportFormat = "zip"
)

const errImportArchiveTooLarge = "archive contents too large"

var (
	maxImportEntrySize    int64 = 100 << 20
	maxImportArchiveBytes int64 = 1 << 30
	maxImportEntries            = 10000
)

// ExportOptions configures checkpoint export.
type ExportOptions struct {
	// Format specifies the archive format (default: tar.gz)
	Format ExportFormat
	// RedactSecrets removes potential secrets from scrollback
	RedactSecrets bool
	// RewritePaths makes paths portable across machines
	RewritePaths bool
	// IncludeScrollback includes scrollback files in export
	IncludeScrollback bool
	// IncludeGitPatch includes git patch file in export
	IncludeGitPatch bool
}

// DefaultExportOptions returns sensible defaults for export.
func DefaultExportOptions() ExportOptions {
	return ExportOptions{
		Format:            FormatTarGz,
		RedactSecrets:     false,
		RewritePaths:      true,
		IncludeScrollback: true,
		IncludeGitPatch:   true,
	}
}

// ExportManifest contains metadata about an exported checkpoint.
type ExportManifest struct {
	Version        int               `json:"version"`
	ExportedAt     time.Time         `json:"exported_at"`
	SessionName    string            `json:"session_name"`
	CheckpointID   string            `json:"checkpoint_id"`
	CheckpointName string            `json:"checkpoint_name"`
	OriginalPath   string            `json:"original_path"`
	Files          []ManifestEntry   `json:"files"`
	Checksums      map[string]string `json:"checksums"`
}

// ManifestEntry describes a file in the export.
type ManifestEntry struct {
	Path     string `json:"path"`
	Size     int64  `json:"size"`
	Checksum string `json:"checksum"`
}

// ImportOptions configures checkpoint import.
type ImportOptions struct {
	// TargetSession overrides the session name on import
	TargetSession string
	// TargetDir overrides the working directory on import
	TargetDir string
	// DefaultWorkingDir is used to expand "${WORKING_DIR}" when TargetDir is
	// empty. When empty, os.Getwd() is used.
	DefaultWorkingDir string
	// ValidateWorkingDir, when non-nil, validates and optionally canonicalizes
	// every effective checkpoint/pane directory before publication. It describes
	// a local project scope; SSH checkpoints require remote path validation.
	ValidateWorkingDir func(string) (string, error)
	// VerifyChecksums validates file integrity on import
	VerifyChecksums bool
	// AllowOverwrite permits overwriting existing checkpoints. Replacement
	// requires native atomic directory exchange; no partial overwrite is used.
	AllowOverwrite bool
}

var (
	redactionConfig *redaction.Config
	redactionMu     sync.RWMutex
)

// SetRedactionConfig sets the global redaction config for checkpoint export redaction.
// Pass nil to use the default redaction config.
func SetRedactionConfig(cfg *redaction.Config) {
	redactionMu.Lock()
	defer redactionMu.Unlock()
	if cfg != nil {
		// bd-pmdpn: deep-copy reference-typed fields so a caller
		// mutating cfg after Set cannot reach into stored state.
		c := cfg.DeepCopy()
		redactionConfig = &c
	} else {
		redactionConfig = nil
	}
}

// Export creates a portable archive of a checkpoint.
func (s *Storage) Export(sessionName, checkpointID string, destPath string, opts ExportOptions) (*ExportManifest, error) {
	if err := privacy.GetDefaultManager().CanPersist(sessionName, privacy.OpExport); err != nil {
		return nil, err
	}
	if opts.IncludeScrollback {
		if err := privacy.GetDefaultManager().CanPersist(sessionName, privacy.OpScrollback); err != nil {
			return nil, err
		}
	}
	if opts.Format == "" {
		opts.Format = FormatTarGz
	}

	// Load the checkpoint
	cp, err := s.Load(sessionName, checkpointID)
	if err != nil {
		return nil, fmt.Errorf("failed to load checkpoint: %w", err)
	}

	// Build the checkpoint directory path
	cpDir, err := s.safeCheckpointDir(sessionName, checkpointID)
	if err != nil {
		return nil, err
	}

	// Do not repackage damaged source bytes with fresh archive checksums.
	integrity := newIntegrityResult()
	cp.checkArtifactChecksums(cpDir, integrity)
	if err := artifactIntegrityError(integrity); err != nil {
		return nil, err
	}

	// Determine output path
	if destPath == "" {
		ext := ".tar.gz"
		if opts.Format == FormatZip {
			ext = ".zip"
		}
		destPath = fmt.Sprintf("%s_%s%s", sessionName, checkpointID, ext)
	}

	// Collect files to export
	var files []string
	seenFiles := make(map[string]struct{})
	addFile := func(file string) {
		if file == "" {
			return
		}
		if _, ok := seenFiles[file]; ok {
			return
		}
		seenFiles[file] = struct{}{}
		files = append(files, file)
	}
	addFile(MetadataFile)
	addFile(SessionFile)

	if opts.IncludeScrollback {
		for _, pane := range cp.Session.Panes {
			addFile(pane.ScrollbackFile)
		}
	}

	if opts.IncludeGitPatch {
		addFile(cp.Git.PatchFile)
	}
	addFile(cp.Git.StatusFile)

	// Create manifest
	manifest := &ExportManifest{
		Version:        1,
		ExportedAt:     time.Now(),
		SessionName:    sessionName,
		CheckpointID:   cp.ID,
		CheckpointName: cp.Name,
		OriginalPath:   cp.WorkingDir,
		Checksums:      make(map[string]string),
	}

	// Prepare checkpoint data (potentially with path rewriting)
	cpData := rewriteCheckpointForExport(cp, opts)
	if err := validateCheckpointArtifactReferences(cpData); err != nil {
		return nil, fmt.Errorf("invalid checkpoint artifact references: %w", err)
	}
	redactedScrollbackFiles, err := prepareRedactedScrollbackArtifacts(cpDir, cpData, opts)
	if err != nil {
		return nil, err
	}

	if err := prepareExportArtifactIntegrity(cpDir, cpData, redactedScrollbackFiles); err != nil {
		return nil, err
	}

	// Finish and close every archive stream before atomically publishing the
	// result. A failed export must not truncate an existing recovery archive.
	switch opts.Format {
	case FormatTarGz:
		err = writeCheckpointExport(destPath, cpDir, func(w io.Writer) error {
			return s.exportTarGz(w, cpDir, cpData, files, opts, manifest, redactedScrollbackFiles)
		})
	case FormatZip:
		err = writeCheckpointExport(destPath, cpDir, func(w io.Writer) error {
			return s.exportZip(w, cpDir, cpData, files, opts, manifest, redactedScrollbackFiles)
		})
	default:
		return nil, fmt.Errorf("unsupported export format: %s", opts.Format)
	}

	if err != nil {
		return nil, err
	}

	return manifest, nil
}

func (s *Storage) exportTarGz(w io.Writer, cpDir string, cp *Checkpoint, files []string, opts ExportOptions, manifest *ExportManifest, preparedFiles map[string][]byte) (err error) {
	gw := gzip.NewWriter(w)
	defer func() {
		if closeErr := gw.Close(); err == nil && closeErr != nil {
			err = fmt.Errorf("closing gzip export stream: %w", closeErr)
		}
	}()

	tw := tar.NewWriter(gw)
	defer func() {
		if closeErr := tw.Close(); err == nil && closeErr != nil {
			err = fmt.Errorf("closing tar export stream: %w", closeErr)
		}
	}()

	// Write metadata.json
	cpJSON, err := json.MarshalIndent(cp, "", "  ")
	if err != nil {
		return fmt.Errorf("failed to marshal checkpoint: %w", err)
	}
	cpJSON, err = encryptCheckpointBytes(cpJSON)
	if err != nil {
		return fmt.Errorf("failed to encrypt checkpoint metadata: %w", err)
	}

	checksum := sha256sum(cpJSON)
	manifest.Checksums[MetadataFile] = checksum
	manifest.Files = append(manifest.Files, ManifestEntry{
		Path:     MetadataFile,
		Size:     int64(len(cpJSON)),
		Checksum: checksum,
	})

	if err := writeTarEntry(tw, MetadataFile, cpJSON); err != nil {
		return err
	}

	sessionJSON, err := json.MarshalIndent(cp.Session, "", "  ")
	if err != nil {
		return fmt.Errorf("failed to marshal session state: %w", err)
	}
	sessionJSON, err = encryptCheckpointBytes(sessionJSON)
	if err != nil {
		return fmt.Errorf("failed to encrypt session state: %w", err)
	}

	checksum = sha256sum(sessionJSON)
	manifest.Checksums[SessionFile] = checksum
	manifest.Files = append(manifest.Files, ManifestEntry{
		Path:     SessionFile,
		Size:     int64(len(sessionJSON)),
		Checksum: checksum,
	})

	if err := writeTarEntry(tw, SessionFile, sessionJSON); err != nil {
		return err
	}

	// Write other files
	for _, file := range files {
		if file == MetadataFile || file == SessionFile {
			continue
		}

		data, prepared := preparedFiles[file]
		if !prepared {
			srcPath, err := resolveExistingCheckpointArtifactPath(cpDir, file)
			if err != nil {
				return fmt.Errorf("invalid checkpoint file path %s: %w", file, err)
			}
			data, err = os.ReadFile(srcPath)
			if err != nil {
				return fmt.Errorf("failed to read checkpoint file %s: %w", file, err)
			}
		}

		if err := verifyExportArtifactBytes(cp, file, data); err != nil {
			return err
		}

		checksum := sha256sum(data)
		manifest.Checksums[file] = checksum
		manifest.Files = append(manifest.Files, ManifestEntry{
			Path:     file,
			Size:     int64(len(data)),
			Checksum: checksum,
		})

		if err := writeTarEntry(tw, file, data); err != nil {
			return err
		}
	}

	// Write manifest
	manifestJSON, err := json.MarshalIndent(manifest, "", "  ")
	if err != nil {
		return fmt.Errorf("failed to marshal manifest: %w", err)
	}
	if err := writeTarEntry(tw, "MANIFEST.json", manifestJSON); err != nil {
		return err
	}

	return nil
}

func (s *Storage) exportZip(w io.Writer, cpDir string, cp *Checkpoint, files []string, opts ExportOptions, manifest *ExportManifest, preparedFiles map[string][]byte) (err error) {
	zw := zip.NewWriter(w)
	defer func() {
		if closeErr := zw.Close(); err == nil && closeErr != nil {
			err = fmt.Errorf("closing zip export stream: %w", closeErr)
		}
	}()

	// Write metadata.json
	cpJSON, err := json.MarshalIndent(cp, "", "  ")
	if err != nil {
		return fmt.Errorf("failed to marshal checkpoint: %w", err)
	}
	cpJSON, err = encryptCheckpointBytes(cpJSON)
	if err != nil {
		return fmt.Errorf("failed to encrypt checkpoint metadata: %w", err)
	}

	checksum := sha256sum(cpJSON)
	manifest.Checksums[MetadataFile] = checksum
	manifest.Files = append(manifest.Files, ManifestEntry{
		Path:     MetadataFile,
		Size:     int64(len(cpJSON)),
		Checksum: checksum,
	})

	if err := writeZipEntry(zw, MetadataFile, cpJSON); err != nil {
		return err
	}

	sessionJSON, err := json.MarshalIndent(cp.Session, "", "  ")
	if err != nil {
		return fmt.Errorf("failed to marshal session state: %w", err)
	}
	sessionJSON, err = encryptCheckpointBytes(sessionJSON)
	if err != nil {
		return fmt.Errorf("failed to encrypt session state: %w", err)
	}

	checksum = sha256sum(sessionJSON)
	manifest.Checksums[SessionFile] = checksum
	manifest.Files = append(manifest.Files, ManifestEntry{
		Path:     SessionFile,
		Size:     int64(len(sessionJSON)),
		Checksum: checksum,
	})

	if err := writeZipEntry(zw, SessionFile, sessionJSON); err != nil {
		return err
	}

	// Write other files
	for _, file := range files {
		if file == MetadataFile || file == SessionFile {
			continue
		}

		data, prepared := preparedFiles[file]
		if !prepared {
			srcPath, err := resolveExistingCheckpointArtifactPath(cpDir, file)
			if err != nil {
				return fmt.Errorf("invalid checkpoint file path %s: %w", file, err)
			}
			data, err = os.ReadFile(srcPath)
			if err != nil {
				return fmt.Errorf("failed to read checkpoint file %s: %w", file, err)
			}
		}

		if err := verifyExportArtifactBytes(cp, file, data); err != nil {
			return err
		}

		checksum := sha256sum(data)
		manifest.Checksums[file] = checksum
		manifest.Files = append(manifest.Files, ManifestEntry{
			Path:     file,
			Size:     int64(len(data)),
			Checksum: checksum,
		})

		if err := writeZipEntry(zw, file, data); err != nil {
			return err
		}
	}

	// Write manifest
	manifestJSON, err := json.MarshalIndent(manifest, "", "  ")
	if err != nil {
		return fmt.Errorf("failed to marshal manifest: %w", err)
	}
	if err := writeZipEntry(zw, "MANIFEST.json", manifestJSON); err != nil {
		return err
	}

	return nil
}

// Import loads a checkpoint from an exported archive. A non-nil checkpoint
// together with an ImportPublicationError means the complete checkpoint was
// published but finalization failed; callers must inspect rather than replay.
func (s *Storage) Import(archivePath string, opts ImportOptions) (*Checkpoint, error) {
	trimmedPath := strings.TrimSuffix(archivePath, ".enc")
	var format ExportFormat
	switch {
	case strings.HasSuffix(trimmedPath, ".tar.gz") || strings.HasSuffix(trimmedPath, ".tgz"):
		format = FormatTarGz
	case strings.HasSuffix(trimmedPath, ".zip"):
		format = FormatZip
	default:
		return nil, fmt.Errorf("unknown archive format: %s", filepath.Ext(archivePath))
	}

	switch format {
	case FormatTarGz:
		return s.importTarGz(archivePath, opts)
	case FormatZip:
		return s.importZip(archivePath, opts)
	default:
		return nil, fmt.Errorf("unsupported import format: %s", format)
	}
}

func openPossiblyEncryptedArchive(archivePath string) ([]byte, bool, error) {
	f, err := os.Open(archivePath)
	if err != nil {
		return nil, false, fmt.Errorf("failed to open archive: %w", err)
	}
	defer f.Close()

	var magic [len(encryption.ArtifactEnvelopeMagic)]byte
	n, readErr := io.ReadFull(f, magic[:])
	if readErr != nil && readErr != io.EOF && readErr != io.ErrUnexpectedEOF {
		return nil, false, fmt.Errorf("failed to inspect archive header: %w", readErr)
	}
	if !encryption.IsEncryptedArtifact(magic[:n]) {
		return nil, false, nil
	}
	if _, err := f.Seek(0, io.SeekStart); err != nil {
		return nil, true, fmt.Errorf("seeking encrypted archive: %w", err)
	}
	encBytes, err := readImportEntryLimited(f, filepath.Base(archivePath), maxImportArchiveBytes+128)
	if err != nil {
		return nil, true, err
	}
	plainBytes, err := decryptCheckpointBytes(encBytes)
	if err != nil {
		return nil, true, fmt.Errorf("decrypting checkpoint archive: %w", err)
	}
	return plainBytes, true, nil
}

func (s *Storage) importTarGz(archivePath string, opts ImportOptions) (*Checkpoint, error) {
	plainArchive, wasEncrypted, err := openPossiblyEncryptedArchive(archivePath)
	if err != nil {
		return nil, err
	}

	var (
		f        *os.File
		gzSource io.Reader
	)
	if wasEncrypted {
		gzSource = bytes.NewReader(plainArchive)
	} else {
		f, err = os.Open(archivePath)
		if err != nil {
			return nil, fmt.Errorf("failed to open archive: %w", err)
		}
		defer f.Close()
		gzSource = f
	}

	gr, err := gzip.NewReader(gzSource)
	if err != nil {
		return nil, fmt.Errorf("failed to create gzip reader: %w", err)
	}
	defer gr.Close()

	// Bound the total decompressed tar byte stream so a crafted gzip bomb of
	// empty entries, PAX headers, or padding cannot burn unbounded CPU/memory
	// inside tar.Reader.Next() before file payload limits trigger.
	const maxInt64 = int64(^uint64(0) >> 1)
	maxExpanded := maxImportArchiveBytes
	overhead := maxImportTarPadding + int64(maxImportEntries)*2048
	if maxExpanded > maxInt64-overhead {
		maxExpanded = maxInt64
	} else {
		maxExpanded += overhead
	}
	limitBytes := maxInt64
	if maxExpanded < maxInt64 {
		limitBytes = maxExpanded + 1
	}
	limitedGR := &io.LimitedReader{R: gr, N: limitBytes}
	tr := tar.NewReader(limitedGR)

	var manifest *ExportManifest
	var cp *Checkpoint
	fileContents := make(map[string][]byte)
	var totalBytes int64
	var entryCount int

	for {
		header, err := tr.Next()
		if err == io.EOF {
			break
		}
		if limitedGR.N == 0 {
			return nil, fmt.Errorf("%s: expanded tar stream exceeds %d bytes", errImportArchiveTooLarge, maxExpanded)
		}
		if err != nil {
			return nil, fmt.Errorf("failed to read tar entry: %w", err)
		}
		entryCount++
		if entryCount > maxImportEntries {
			return nil, fmt.Errorf("%s: exceeds %d entries", errImportArchiveTooLarge, maxImportEntries)
		}
		skipEntry, err := validateTarImportEntry(header)
		if err != nil {
			return nil, err
		}
		if skipEntry {
			continue
		}
		if _, exists := fileContents[header.Name]; exists {
			return nil, fmt.Errorf("archive contains duplicate entry: %s", header.Name)
		}

		data, err := readImportEntryLimited(tr, header.Name, maxImportEntrySize)
		if limitedGR.N == 0 {
			return nil, fmt.Errorf("%s: expanded tar stream exceeds %d bytes", errImportArchiveTooLarge, maxExpanded)
		}
		if err != nil {
			return nil, err
		}
		if err := storeImportEntry(fileContents, &totalBytes, header.Name, data); err != nil {
			return nil, err
		}

		switch header.Name {
		case "MANIFEST.json":
			manifest = &ExportManifest{}
			if err := json.Unmarshal(data, manifest); err != nil {
				return nil, fmt.Errorf("failed to parse manifest: %w", err)
			}
		case MetadataFile:
			plainMeta, err := decryptCheckpointBytes(data)
			if err != nil {
				return nil, fmt.Errorf("failed to decrypt checkpoint metadata: %w", err)
			}
			cp = &Checkpoint{}
			if err := json.Unmarshal(plainMeta, cp); err != nil {
				return nil, fmt.Errorf("failed to parse checkpoint: %w", err)
			}
		}
	}
	if limitedGR.N == 0 {
		return nil, fmt.Errorf("%s: expanded tar stream exceeds %d bytes", errImportArchiveTooLarge, maxExpanded)
	}

	// Tar EOF can precede gzip checksum validation. Finish the compressed
	// stream before any imported checkpoint can be created or overwritten.
	if err := validateTarGzipEnd(gr); err != nil {
		return nil, err
	}
	// Close all input streams before publication too: a close error must not
	// discard the identity of an import that already changed recovery state.
	if err := gr.Close(); err != nil {
		return nil, fmt.Errorf("closing gzip archive reader: %w", err)
	}
	if f != nil {
		if err := f.Close(); err != nil {
			return nil, fmt.Errorf("closing archive file: %w", err)
		}
	}
	return s.finishCheckpointImport(cp, manifest, fileContents, opts)
}

func (s *Storage) importZip(archivePath string, opts ImportOptions) (*Checkpoint, error) {
	plainArchive, wasEncrypted, err := openPossiblyEncryptedArchive(archivePath)
	if err != nil {
		return nil, err
	}

	var (
		zrc *zip.ReadCloser
		zr  *zip.Reader
	)
	if wasEncrypted {
		zr, err = zip.NewReader(bytes.NewReader(plainArchive), int64(len(plainArchive)))
		if err != nil {
			return nil, fmt.Errorf("failed to open decrypted zip archive: %w", err)
		}
	} else {
		zrc, err = zip.OpenReader(archivePath)
		if err != nil {
			return nil, fmt.Errorf("failed to open zip archive: %w", err)
		}
		defer zrc.Close()
		zr = &zrc.Reader
	}

	var manifest *ExportManifest
	var cp *Checkpoint
	fileContents := make(map[string][]byte)
	var totalBytes int64
	var entryCount int

	for _, f := range zr.File {
		entryCount++
		if entryCount > maxImportEntries {
			return nil, fmt.Errorf("%s: exceeds %d entries", errImportArchiveTooLarge, maxImportEntries)
		}
		skipEntry, err := validateZipImportEntry(f)
		if err != nil {
			return nil, err
		}
		if skipEntry {
			continue
		}
		if _, exists := fileContents[f.Name]; exists {
			return nil, fmt.Errorf("archive contains duplicate entry: %s", f.Name)
		}

		rc, err := f.Open()
		if err != nil {
			return nil, fmt.Errorf("failed to open %s: %w", f.Name, err)
		}

		data, readErr := readImportEntryLimited(rc, f.Name, maxImportEntrySize)
		closeErr := rc.Close()
		if readErr != nil {
			return nil, readErr
		}
		if closeErr != nil {
			return nil, fmt.Errorf("failed to close %s: %w", f.Name, closeErr)
		}
		if err := storeImportEntry(fileContents, &totalBytes, f.Name, data); err != nil {
			return nil, err
		}

		switch f.Name {
		case "MANIFEST.json":
			manifest = &ExportManifest{}
			if err := json.Unmarshal(data, manifest); err != nil {
				return nil, fmt.Errorf("failed to parse manifest: %w", err)
			}
		case MetadataFile:
			plainMeta, err := decryptCheckpointBytes(data)
			if err != nil {
				return nil, fmt.Errorf("failed to decrypt checkpoint metadata: %w", err)
			}
			cp = &Checkpoint{}
			if err := json.Unmarshal(plainMeta, cp); err != nil {
				return nil, fmt.Errorf("failed to parse checkpoint: %w", err)
			}
		}
	}
	if zrc != nil {
		if err := zrc.Close(); err != nil {
			return nil, fmt.Errorf("closing zip archive: %w", err)
		}
	}
	return s.finishCheckpointImport(cp, manifest, fileContents, opts)
}

// Both archive readers share all validation, override and publication rules.
func (s *Storage) finishCheckpointImport(cp *Checkpoint, manifest *ExportManifest, fileContents map[string][]byte, opts ImportOptions) (*Checkpoint, error) {
	if cp == nil {
		return nil, fmt.Errorf("archive missing %s", MetadataFile)
	}

	if opts.VerifyChecksums {
		if err := verifyImportChecksums(fileContents, manifest); err != nil {
			return nil, err
		}
	}
	if err := validateImportedSessionState(fileContents, cp); err != nil {
		return nil, err
	}
	if err := validateImportedManifestMetadata(manifest, cp); err != nil {
		return nil, err
	}
	if err := validateImportedArchiveFiles(fileContents, cp); err != nil {
		return nil, err
	}

	// Embedded payload integrity is mandatory when present, independently
	// of the optional outer archive manifest check, and before any overwrite.
	if err := verifyImportedArtifactIntegrity(cp, fileContents); err != nil {
		return nil, err
	}

	// Validate any encrypted payload artifacts (and re-encrypt under the active
	// key when checkpoint encryption is enabled) before publishing to disk.
	encryptOnDisk := isCheckpointEncryptionEnabled()
	for _, rel := range checkpointPayloadFiles(cp) {
		raw, ok := fileContents[rel]
		if !ok {
			continue
		}
		if !encryptOnDisk && !encryption.IsEncryptedArtifact(raw) {
			continue
		}
		plain, err := decryptCheckpointBytes(raw)
		if err != nil {
			return nil, fmt.Errorf("decrypting imported checkpoint artifact %s: %w", rel, err)
		}
		stored := plain
		if encryptOnDisk {
			stored, err = encryptCheckpointBytes(plain)
			if err != nil {
				return nil, fmt.Errorf("encrypting imported checkpoint artifact %s: %w", rel, err)
			}
		}
		fileContents[rel] = stored
		if cp.ArtifactIntegrity != nil {
			cp.ArtifactIntegrity.Files[rel] = checksumArtifactBytes(stored)
		}
	}

	sessionName := cp.SessionName

	// Apply overrides
	if opts.TargetSession != "" {
		sessionName = opts.TargetSession
	}
	cp.SessionName = sessionName

	// Enforce privacy mode before persisting an imported checkpoint to disk
	// (matches Create and Export).
	if err := privacy.GetDefaultManager().CanPersist(sessionName, privacy.OpCheckpoint); err != nil {
		return nil, fmt.Errorf("checkpoint import blocked: %w", err)
	}

	// Retain pane topology when relocating an archive. The manifest preserves
	// the original root even when exported metadata uses portable placeholders.
	originalDir := cp.WorkingDir
	relocate := opts.TargetDir != "" || cp.WorkingDir == "${WORKING_DIR}"
	if originalDir == "${WORKING_DIR}" && manifest != nil {
		originalDir = manifest.OriginalPath
	}
	if opts.TargetDir != "" {
		cp.WorkingDir = opts.TargetDir
	} else if cp.WorkingDir == "${WORKING_DIR}" {
		if cp.RemoteHost != "" {
			// A local cwd/default project does not identify the SSH host's
			// directory. Without an explicit override, retain the captured root.
			if err := validateCheckpointDirectoryPath(originalDir, true); err != nil {
				return nil, fmt.Errorf("remote checkpoint requires target_dir: %w", err)
			}
			cp.WorkingDir = originalDir
		} else if strings.TrimSpace(opts.DefaultWorkingDir) != "" {
			cp.WorkingDir = opts.DefaultWorkingDir
		} else {
			cwd, err := os.Getwd()
			if err != nil {
				return nil, fmt.Errorf("failed to get current directory for path expansion: %w", err)
			}
			cp.WorkingDir = cwd
		}
	}
	if cp.WorkingDir != "" && cp.RemoteHost == "" {
		absoluteDir, err := filepath.Abs(cp.WorkingDir)
		if err != nil {
			return nil, fmt.Errorf("invalid checkpoint working directory: %w", err)
		}
		cp.WorkingDir = absoluteDir
	}
	if opts.ValidateWorkingDir != nil {
		if cp.RemoteHost != "" {
			return nil, fmt.Errorf("checkpoint belongs to SSH host %q; its paths cannot be validated against a local project", cp.RemoteHost)
		}
		validatedDir, err := opts.ValidateWorkingDir(cp.WorkingDir)
		if err != nil {
			return nil, fmt.Errorf("invalid checkpoint working directory: %w", err)
		}
		cp.WorkingDir = validatedDir
	}
	if cp.WorkingDir != "" {
		if err := validateCheckpointDirectoryPath(cp.WorkingDir, cp.RemoteHost != ""); err != nil {
			return nil, fmt.Errorf("invalid checkpoint working directory: %w", err)
		}
	}
	for i := range cp.Session.Panes {
		pane := &cp.Session.Panes[i]
		if pane.WorkingDir == "" {
			continue
		}
		directory, err := checkpointPaneDirectory(pane.WorkingDir, originalDir, cp.WorkingDir, relocate, cp.RemoteHost != "")
		if err != nil {
			return nil, fmt.Errorf("invalid checkpoint pane %d.%d directory: %w", pane.WindowIndex, pane.Index, err)
		}
		if err := validateCheckpointDirectoryPath(directory, cp.RemoteHost != ""); err != nil {
			return nil, fmt.Errorf("invalid checkpoint pane %d.%d directory: %w", pane.WindowIndex, pane.Index, err)
		}
		if opts.ValidateWorkingDir != nil {
			directory, err = opts.ValidateWorkingDir(directory)
			if err != nil {
				return nil, fmt.Errorf("invalid checkpoint pane %d.%d directory: %w", pane.WindowIndex, pane.Index, err)
			}
		}
		pane.WorkingDir = directory
	}

	cpJSON, err := json.MarshalIndent(cp, "", "  ")
	if err != nil {
		return nil, fmt.Errorf("failed to marshal imported checkpoint: %w", err)
	}
	cpJSON, err = encryptCheckpointBytes(cpJSON)
	if err != nil {
		return nil, fmt.Errorf("failed to encrypt imported checkpoint metadata: %w", err)
	}
	fileContents[MetadataFile] = cpJSON

	sessionJSON, err := json.MarshalIndent(cp.Session, "", "  ")
	if err != nil {
		return nil, fmt.Errorf("failed to marshal imported session state: %w", err)
	}
	sessionJSON, err = encryptCheckpointBytes(sessionJSON)
	if err != nil {
		return nil, fmt.Errorf("failed to encrypt imported session state: %w", err)
	}
	fileContents[SessionFile] = sessionJSON

	cpDir, err := s.safeCheckpointDir(sessionName, cp.ID)
	if err != nil {
		return nil, fmt.Errorf("invalid imported checkpoint metadata: %w", err)
	}
	published, err := publishCheckpointImport(cpDir, fileContents, opts.AllowOverwrite)
	if err != nil && !published {
		return nil, err
	}
	return cp, err
}

// Helper functions

func writeTarEntry(tw *tar.Writer, name string, data []byte) error {
	header := &tar.Header{
		Name:    name,
		Mode:    0644,
		Size:    int64(len(data)),
		ModTime: time.Now(),
	}
	if err := tw.WriteHeader(header); err != nil {
		return fmt.Errorf("failed to write tar header for %s: %w", name, err)
	}
	if _, err := tw.Write(data); err != nil {
		return fmt.Errorf("failed to write tar content for %s: %w", name, err)
	}
	return nil
}

func writeZipEntry(zw *zip.Writer, name string, data []byte) error {
	w, err := zw.Create(name)
	if err != nil {
		return fmt.Errorf("failed to create zip entry for %s: %w", name, err)
	}
	if _, err := w.Write(data); err != nil {
		return fmt.Errorf("failed to write zip content for %s: %w", name, err)
	}
	return nil
}

func validateTarImportEntry(header *tar.Header) (bool, error) {
	if header == nil {
		return false, fmt.Errorf("archive contains nil tar header")
	}
	switch header.Typeflag {
	case tar.TypeReg, tar.TypeRegA:
		if err := validateImportEntryName(header.Name); err != nil {
			return false, err
		}
		return false, nil
	case tar.TypeDir:
		if err := validateImportDirectoryEntryName(header.Name); err != nil {
			return false, err
		}
		return true, nil
	default:
		return false, fmt.Errorf("archive contains non-regular entry: %s", header.Name)
	}
}

func validateZipImportEntry(f *zip.File) (bool, error) {
	if f == nil {
		return false, fmt.Errorf("archive contains nil zip entry")
	}
	info := f.FileInfo()
	if info.IsDir() {
		if err := validateImportDirectoryEntryName(f.Name); err != nil {
			return false, err
		}
		return true, nil
	}
	if err := validateImportEntryName(f.Name); err != nil {
		return false, err
	}
	if !info.Mode().IsRegular() {
		return false, fmt.Errorf("archive contains non-regular entry: %s", f.Name)
	}
	return false, nil
}

func validateImportDirectoryEntryName(name string) error {
	return validateImportEntryName(strings.TrimSuffix(name, "/"))
}

func validateImportEntryName(name string) error {
	if name == "" {
		return fmt.Errorf("archive contains empty entry name")
	}
	if strings.Contains(name, `\`) {
		return fmt.Errorf("invalid path in archive (backslash path separator): %s", name)
	}
	for _, segment := range strings.Split(name, "/") {
		if strings.Contains(segment, ":") {
			return fmt.Errorf("invalid path in archive (colon path segment): %s", name)
		}
	}
	if filepath.IsAbs(name) {
		return fmt.Errorf("invalid path in archive (absolute path): %s", name)
	}
	cleanName := path.Clean(name)
	if cleanName == "." || cleanName != name {
		return fmt.Errorf("invalid path in archive (non-canonical path): %s", name)
	}
	if !isPathWithinDir(".", name) {
		return fmt.Errorf("invalid path in archive (path traversal attempt): %s", name)
	}
	return nil
}

func storeImportEntry(fileContents map[string][]byte, totalBytes *int64, name string, data []byte) error {
	nextTotal := *totalBytes + int64(len(data))
	if nextTotal > maxImportArchiveBytes {
		return fmt.Errorf("%s: exceeds %d bytes", errImportArchiveTooLarge, maxImportArchiveBytes)
	}
	fileContents[name] = data
	*totalBytes = nextTotal
	return nil
}

func readImportEntryLimited(r io.Reader, name string, limit int64) ([]byte, error) {
	if limit <= 0 {
		return nil, fmt.Errorf("invalid import size limit for %s: %d", name, limit)
	}

	reader := &io.LimitedReader{R: r, N: limit + 1}
	data, err := io.ReadAll(reader)
	if err != nil {
		return nil, fmt.Errorf("failed to read %s: %w", name, err)
	}
	if int64(len(data)) > limit {
		return nil, fmt.Errorf("archive entry too large: %s exceeds %d bytes", name, limit)
	}
	return data, nil
}

func sha256sum(data []byte) string {
	h := sha256.Sum256(data)
	return hex.EncodeToString(h[:])
}

type redactedScrollbackArtifact struct {
	data        []byte
	raw         []byte
	compacted   bool
	compression string
}

func prepareRedactedScrollbackArtifacts(cpDir string, cp *Checkpoint, opts ExportOptions) (map[string][]byte, error) {
	if !opts.RedactSecrets || !opts.IncludeScrollback {
		return nil, nil
	}

	prepared := make(map[string][]byte)
	for i := range cp.Session.Panes {
		pane := &cp.Session.Panes[i]
		if pane.ScrollbackFile == "" {
			continue
		}

		srcPath, err := resolveExistingCheckpointArtifactPath(cpDir, pane.ScrollbackFile)
		if err != nil {
			return nil, fmt.Errorf("invalid checkpoint file path %s: %w", pane.ScrollbackFile, err)
		}
		data, err := os.ReadFile(srcPath)
		if err != nil {
			return nil, fmt.Errorf("failed to read checkpoint file %s: %w", pane.ScrollbackFile, err)
		}
		if err := verifyExportArtifactBytes(cp, pane.ScrollbackFile, data); err != nil {
			return nil, err
		}
		artifact, err := redactScrollbackArtifact(pane.ScrollbackFile, data)
		if err != nil {
			return nil, fmt.Errorf("redacting scrollback file %s: %w", pane.ScrollbackFile, err)
		}

		prepared[pane.ScrollbackFile] = artifact.data
		if pane.Scrollback != nil {
			summary := *pane.Scrollback
			summary.Captured = true
			summary.ArtifactPreserved = true
			summary.Compacted = artifact.compacted
			summary.Compression = artifact.compression
			summary.LineCount = countLines(string(artifact.raw))
			summary.RawBytes = len(artifact.raw)
			summary.StoredBytes = int64(len(artifact.data))
			pane.Scrollback = &summary
		}
		pane.ScrollbackLines = countLines(string(artifact.raw))
	}

	return prepared, nil
}

func redactSecrets(data []byte) []byte {
	redactionMu.RLock()
	cfg := redactionConfig
	redactionMu.RUnlock()

	var effective redaction.Config
	if cfg == nil {
		effective = redaction.DefaultConfig()
	} else {
		effective = *cfg
	}
	// Export redaction is explicitly requested by flag; always redact.
	effective.Mode = redaction.ModeRedact

	result := redaction.ScanAndRedact(string(data), effective)
	return []byte(result.Output)
}

func redactScrollbackArtifact(path string, data []byte) (redactedScrollbackArtifact, error) {
	plain, err := decryptCheckpointBytes(data)
	if err != nil {
		return redactedScrollbackArtifact{}, fmt.Errorf("decrypting scrollback before redaction: %w", err)
	}
	if filepath.Ext(path) != ".gz" {
		redacted := redactSecrets(plain)
		stored, err := encryptCheckpointBytes(redacted)
		if err != nil {
			return redactedScrollbackArtifact{}, fmt.Errorf("encrypting redacted scrollback: %w", err)
		}
		return redactedScrollbackArtifact{
			data: stored,
			raw:  redacted,
		}, nil
	}

	decompressed, err := gzipDecompress(plain)
	if err != nil {
		return redactedScrollbackArtifact{}, fmt.Errorf("decompressing compressed scrollback: %w", err)
	}
	redacted := redactSecrets(decompressed)
	recompressed, err := gzipCompress(redacted)
	if err != nil {
		return redactedScrollbackArtifact{}, fmt.Errorf("recompressing redacted scrollback: %w", err)
	}
	stored, err := encryptCheckpointBytes(recompressed)
	if err != nil {
		return redactedScrollbackArtifact{}, fmt.Errorf("encrypting redacted compressed scrollback: %w", err)
	}
	return redactedScrollbackArtifact{
		data:        stored,
		raw:         redacted,
		compacted:   true,
		compression: scrollbackCompressionGzip,
	}, nil
}

func rewriteCheckpointForExport(cp *Checkpoint, opts ExportOptions) *Checkpoint {
	result := *cp
	result.Session.WindowLayouts = cloneWindowLayouts(cp.Session.WindowLayouts)
	result.Session.Panes = clonePaneStatesForExport(cp.Session.Panes)
	if opts.RewritePaths && result.WorkingDir != "" {
		result.WorkingDir = "${WORKING_DIR}"
		for i := range result.Session.Panes {
			pane := &result.Session.Panes[i]
			if rel, ok := relativeCheckpointDirectory(cp.WorkingDir, pane.WorkingDir, cp.RemoteHost != ""); ok {
				pane.WorkingDir = "${WORKING_DIR}"
				if rel != "." {
					pane.WorkingDir += "/" + filepath.ToSlash(rel)
				}
			}
		}
	}
	if !opts.IncludeScrollback && result.Session.Panes != nil {
		for i := range result.Session.Panes {
			result.Session.Panes[i].ScrollbackFile = ""
			result.Session.Panes[i].ScrollbackLines = 0
			result.Session.Panes[i].Scrollback = nil
		}
	}
	if !opts.IncludeGitPatch {
		result.Git.PatchFile = ""
		result.Git.UntrackedCaptured = 0
	}
	return &result
}

func clonePaneStatesForExport(panes []PaneState) []PaneState {
	if panes == nil {
		return nil
	}
	cloned := make([]PaneState, len(panes))
	copy(cloned, panes)
	for i := range cloned {
		if cloned[i].Scrollback == nil {
			continue
		}
		summary := *cloned[i].Scrollback
		cloned[i].Scrollback = &summary
	}
	return cloned
}

func validateImportOverwrite(cpDir string, fileContents map[string][]byte) error {
	if _, err := os.Stat(cpDir); err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		return fmt.Errorf("failed to inspect existing checkpoint directory: %w", err)
	}

	incomingFiles := make(map[string]struct{}, len(fileContents))
	for name := range fileContents {
		if name == "MANIFEST.json" {
			continue
		}
		incomingFiles[name] = struct{}{}
	}

	var staleFiles []string
	err := filepath.WalkDir(cpDir, func(path string, d os.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if path == cpDir || d.IsDir() {
			return nil
		}

		relPath, err := filepath.Rel(cpDir, path)
		if err != nil {
			return err
		}
		relPath = filepath.ToSlash(relPath)
		if _, ok := incomingFiles[relPath]; !ok {
			staleFiles = append(staleFiles, relPath)
		}
		return nil
	})
	if err != nil {
		return fmt.Errorf("failed to inspect existing checkpoint directory: %w", err)
	}

	if len(staleFiles) == 0 {
		return nil
	}
	if len(staleFiles) == 1 {
		return fmt.Errorf("overwrite would leave stale checkpoint artifact behind: %s", staleFiles[0])
	}
	return fmt.Errorf("overwrite would leave stale checkpoint artifacts behind: %s", strings.Join(staleFiles, ", "))
}

func verifyImportChecksums(fileContents map[string][]byte, manifest *ExportManifest) error {
	if manifest == nil {
		return fmt.Errorf("checksum verification requested but archive missing MANIFEST.json")
	}
	if err := validateImportManifestEntries(fileContents, manifest); err != nil {
		return err
	}

	for file, data := range fileContents {
		if file == "MANIFEST.json" {
			continue
		}
		expectedSum, ok := manifest.Checksums[file]
		if !ok {
			return fmt.Errorf("manifest missing checksum for %s", file)
		}
		actualSum := sha256sum(data)
		if actualSum != expectedSum {
			return fmt.Errorf("checksum mismatch for %s: expected %s, got %s", file, expectedSum, actualSum)
		}
	}

	for file := range manifest.Checksums {
		if file == "MANIFEST.json" {
			continue
		}
		if _, ok := fileContents[file]; !ok {
			return fmt.Errorf("manifest lists missing file: %s", file)
		}
	}

	return nil
}

func validateImportManifestEntries(fileContents map[string][]byte, manifest *ExportManifest) error {
	if len(manifest.Files) == 0 {
		return nil
	}

	seen := make(map[string]struct{}, len(manifest.Files))
	for _, entry := range manifest.Files {
		if entry.Path == "MANIFEST.json" {
			return fmt.Errorf("manifest must not list MANIFEST.json")
		}
		if err := validateImportEntryName(entry.Path); err != nil {
			return fmt.Errorf("invalid manifest entry path %q: %w", entry.Path, err)
		}
		if _, ok := seen[entry.Path]; ok {
			return fmt.Errorf("manifest contains duplicate file entry: %s", entry.Path)
		}
		seen[entry.Path] = struct{}{}

		expectedSum, ok := manifest.Checksums[entry.Path]
		if !ok {
			return fmt.Errorf("manifest file entry missing checksum map entry for %s", entry.Path)
		}
		if entry.Checksum != expectedSum {
			return fmt.Errorf("manifest entry checksum mismatch for %s: files entry has %s, checksums map has %s", entry.Path, entry.Checksum, expectedSum)
		}

		data, ok := fileContents[entry.Path]
		if !ok {
			return fmt.Errorf("manifest lists missing file: %s", entry.Path)
		}
		if entry.Size != int64(len(data)) {
			return fmt.Errorf("manifest entry size mismatch for %s: expected %d, got %d", entry.Path, entry.Size, len(data))
		}
	}

	for file := range manifest.Checksums {
		if file == "MANIFEST.json" {
			continue
		}
		if _, ok := seen[file]; !ok {
			return fmt.Errorf("manifest checksums missing file entry for %s", file)
		}
	}

	return nil
}

func validateImportedSessionState(fileContents map[string][]byte, cp *Checkpoint) error {
	sessionData, ok := fileContents[SessionFile]
	if !ok {
		return fmt.Errorf("archive missing %s", SessionFile)
	}

	plainSession, err := decryptCheckpointBytes(sessionData)
	if err != nil {
		return fmt.Errorf("failed to decrypt session state: %w", err)
	}

	var session SessionState
	if err := json.Unmarshal(plainSession, &session); err != nil {
		return fmt.Errorf("failed to parse session state: %w", err)
	}

	metadataJSON, err := json.Marshal(cp.Session)
	if err != nil {
		return fmt.Errorf("failed to marshal checkpoint session state: %w", err)
	}
	sessionJSON, err := json.Marshal(session)
	if err != nil {
		return fmt.Errorf("failed to marshal imported session state: %w", err)
	}
	if !bytes.Equal(metadataJSON, sessionJSON) {
		return fmt.Errorf("archive %s does not match %s session state", SessionFile, MetadataFile)
	}

	return nil
}

func validateImportedManifestMetadata(manifest *ExportManifest, cp *Checkpoint) error {
	if manifest == nil {
		return nil
	}
	if manifest.SessionName != "" && manifest.SessionName != cp.SessionName {
		return fmt.Errorf("manifest session name %q does not match %s session name %q", manifest.SessionName, MetadataFile, cp.SessionName)
	}
	if manifest.CheckpointID != "" && manifest.CheckpointID != cp.ID {
		return fmt.Errorf("manifest checkpoint id %q does not match %s checkpoint id %q", manifest.CheckpointID, MetadataFile, cp.ID)
	}
	if manifest.CheckpointName != "" && manifest.CheckpointName != cp.Name {
		return fmt.Errorf("manifest checkpoint name %q does not match %s checkpoint name %q", manifest.CheckpointName, MetadataFile, cp.Name)
	}

	return nil
}

func validateImportedArchiveFiles(fileContents map[string][]byte, cp *Checkpoint) error {
	if err := validateCheckpointArtifactReferences(cp); err != nil {
		return err
	}

	expectedFiles := expectedManifestFiles(cp)
	for name := range fileContents {
		if name == "MANIFEST.json" {
			continue
		}
		if !isPathWithinDir(".", name) {
			return fmt.Errorf("invalid path in archive (path traversal attempt): %s", name)
		}
		if _, ok := expectedFiles[name]; !ok {
			return fmt.Errorf("archive contains unexpected file: %s", name)
		}
	}

	for _, pane := range cp.Session.Panes {
		if pane.ScrollbackFile == "" {
			continue
		}
		if _, ok := fileContents[pane.ScrollbackFile]; !ok {
			return fmt.Errorf("archive missing scrollback referenced by metadata: %s", pane.ScrollbackFile)
		}
	}
	if cp.Git.PatchFile != "" {
		if _, ok := fileContents[cp.Git.PatchFile]; !ok {
			return fmt.Errorf("archive missing git patch referenced by metadata: %s", cp.Git.PatchFile)
		}
	}
	if cp.Git.StatusFile != "" {
		if _, ok := fileContents[cp.Git.StatusFile]; !ok {
			return fmt.Errorf("archive missing git status referenced by metadata: %s", cp.Git.StatusFile)
		}
	}

	return nil
}

func validateCheckpointArtifactReferences(cp *Checkpoint) error {
	for _, pane := range cp.Session.Panes {
		if pane.ScrollbackFile == "" {
			continue
		}
		if err := validateImportEntryName(pane.ScrollbackFile); err != nil {
			return fmt.Errorf("invalid scrollback path for pane %s: %w", pane.ID, err)
		}
		cleanPath := filepath.ToSlash(filepath.Clean(pane.ScrollbackFile))
		if cleanPath == PanesDir || !strings.HasPrefix(cleanPath, PanesDir+"/") {
			return fmt.Errorf("invalid scrollback path for pane %s: must be under %s/: %s", pane.ID, PanesDir, pane.ScrollbackFile)
		}
	}

	if err := validateGitArtifactReference("git patch", cp.Git.PatchFile); err != nil {
		return err
	}
	if err := validateGitArtifactReference("git status", cp.Git.StatusFile); err != nil {
		return err
	}
	if cp.Git.PatchFile != "" && cp.Git.PatchFile == cp.Git.StatusFile {
		return fmt.Errorf("invalid git artifact paths: patch and status must be distinct: %s", cp.Git.PatchFile)
	}

	return nil
}

func validateGitArtifactReference(kind, artifactPath string) error {
	if artifactPath == "" {
		return nil
	}
	if err := validateImportEntryName(artifactPath); err != nil {
		return fmt.Errorf("invalid %s path: %w", kind, err)
	}
	cleanPath := filepath.ToSlash(filepath.Clean(artifactPath))
	switch cleanPath {
	case MetadataFile, SessionFile, "MANIFEST.json":
		return fmt.Errorf("invalid %s path: must not alias reserved checkpoint file: %s", kind, artifactPath)
	}
	if cleanPath == PanesDir || strings.HasPrefix(cleanPath, PanesDir+"/") {
		return fmt.Errorf("invalid %s path: must not be under %s/: %s", kind, PanesDir, artifactPath)
	}
	return nil
}

// isPathWithinDir checks if a path (after cleaning) stays within the base directory.
// This prevents path traversal attacks like "../../../etc/passwd".
func isPathWithinDir(baseDir, targetPath string) bool {
	// Clean and make absolute
	cleanBase := filepath.Clean(baseDir)
	fullPath := targetPath
	if !filepath.IsAbs(fullPath) {
		fullPath = filepath.Join(cleanBase, targetPath)
	}
	cleanPath := filepath.Clean(fullPath)

	// The clean path must be within or equal to the base directory
	// Use filepath.Rel to check - if it requires ".." then it's outside
	rel, err := filepath.Rel(cleanBase, cleanPath)
	if err != nil {
		return false
	}

	return !pathEscapesBase(rel)
}

// isPathWithinDirResolved validates a path after resolving symlinks to prevent TOCTOU attacks.
// Returns the resolved absolute path if valid, or an error if the path escapes the base directory.
func isPathWithinDirResolved(baseDir, targetPath string) (string, error) {
	// First do textual validation (fast path)
	if !isPathWithinDir(baseDir, targetPath) {
		return "", fmt.Errorf("path escapes base directory: %s", targetPath)
	}

	// Resolve symlinks in the base directory to get canonical path
	resolvedBase, err := filepath.EvalSymlinks(baseDir)
	if err != nil {
		// If base doesn't exist yet, fall back to Clean
		resolvedBase = filepath.Clean(baseDir)
	}

	// Build the full path
	fullPath := targetPath
	if !filepath.IsAbs(fullPath) {
		fullPath = filepath.Join(resolvedBase, targetPath)
	}

	// For the target, resolve parent directories but not the final component
	// (since we're about to create it). This catches symlink attacks in intermediate dirs.
	parentDir := filepath.Dir(fullPath)

	// Try to resolve symlinks in the parent path (if it exists)
	resolvedParent, err := filepath.EvalSymlinks(parentDir)
	if err == nil {
		// Verify the resolved parent is still within base
		relParent, err := filepath.Rel(resolvedBase, resolvedParent)
		if err != nil || pathEscapesBase(relParent) {
			return "", fmt.Errorf("symlink escape detected in path: %s", targetPath)
		}
		// Reconstruct full path with resolved parent
		fullPath = filepath.Join(resolvedParent, filepath.Base(fullPath))
	}

	// Final validation: clean path must be within resolved base
	cleanPath := filepath.Clean(fullPath)
	rel, err := filepath.Rel(resolvedBase, cleanPath)
	if err != nil || pathEscapesBase(rel) {
		return "", fmt.Errorf("resolved path escapes base directory: %s", targetPath)
	}

	return cleanPath, nil
}

func pathEscapesBase(rel string) bool {
	return rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) || filepath.IsAbs(rel)
}
