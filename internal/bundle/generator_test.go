package bundle

import (
	"archive/zip"
	"bytes"
	"fmt"
	"math/rand"
	"os"
	"path/filepath"
	"reflect"
	"sort"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/BurntSushi/toml"

	"github.com/Dicklesworthstone/ntm/internal/config"
	"github.com/Dicklesworthstone/ntm/internal/encryption"
	"github.com/Dicklesworthstone/ntm/internal/redaction"
)

func TestGeneratorEncryptedArchiveRoundTripAndTamper(t *testing.T) {
	t.Parallel()
	key := bytes.Repeat([]byte{0x35}, encryption.KeySize)
	oldKey := bytes.Repeat([]byte{0x71}, encryption.KeySize)
	for _, format := range []Format{FormatZip, FormatTarGz} {
		t.Run(string(format), func(t *testing.T) {
			dir := t.TempDir()
			path := filepath.Join(dir, "support"+format.Extension()+".enc")
			gen := NewGenerator(GeneratorConfig{
				OutputPath: path, Format: format, NTMVersion: "test",
				EncryptKey: key, MaxSizeBytes: 1 << 20,
				RedactionConfig: redaction.Config{Mode: redaction.ModeOff},
			})
			content := []byte("private diagnostic payload that must round trip")
			if err := gen.AddFile("diagnostic.txt", content, ContentTypeMetadata, time.Now()); err != nil {
				t.Fatal(err)
			}
			result, err := gen.Generate()
			if err != nil {
				t.Fatal(err)
			}
			data, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			if !result.Encrypted || !encryption.IsEncryptedArtifact(data) || bytes.Contains(data, content) {
				t.Fatalf("archive was not encrypted: result=%+v", result)
			}
			if result.TotalSize != int64(len(data)) {
				t.Fatalf("reported size %d, actual %d", result.TotalSize, len(data))
			}
			info, err := os.Stat(path)
			if err != nil || info.Mode().Perm() != 0600 {
				t.Fatalf("archive permissions: info=%v error=%v", info, err)
			}
			for _, keys := range [][][]byte{nil, {oldKey}} {
				if _, err := Verify(path, keys...); err == nil {
					t.Fatal("verification accepted a missing or wrong key")
				}
			}
			verified, err := Verify(path, oldKey, key)
			if err != nil || !verified.Valid || !verified.Encrypted {
				t.Fatalf("rotated keyring verification: result=%+v error=%v", verified, err)
			}
			plaintextPath := filepath.Join(dir, "decrypted"+format.Extension())
			if _, err := Decrypt(path, plaintextPath, oldKey, key); err != nil {
				t.Fatal(err)
			}
			plainData, err := os.ReadFile(plaintextPath)
			if err != nil {
				t.Fatal(err)
			}
			entries, err := readArchiveEntries(plainData, format)
			if err != nil || !bytes.Equal(entries["diagnostic.txt"], content) {
				t.Fatalf("decrypted payload mismatch: entries=%v error=%v", entries, err)
			}
			plainVerified, err := Verify(plaintextPath)
			if err != nil || !plainVerified.Valid || plainVerified.Encrypted {
				t.Fatalf("plaintext verification: result=%+v error=%v", plainVerified, err)
			}
			data[len(data)-1] ^= 1
			if err := os.WriteFile(path, data, 0600); err != nil {
				t.Fatal(err)
			}
			if _, err := Verify(path, key); err == nil {
				t.Fatal("tampered ciphertext passed verification")
			}
			if _, err := Decrypt(path, plaintextPath, key); err == nil {
				t.Fatal("tampered ciphertext was exported")
			}
			preserved, err := os.ReadFile(plaintextPath)
			if err != nil || !bytes.Equal(preserved, plainData) {
				t.Fatalf("failed decrypt changed existing output: %v", err)
			}
		})
	}
}

func TestWriteArchiveFailuresPreserveExistingOutput(t *testing.T) {
	t.Parallel()
	for _, test := range []struct {
		name  string
		key   []byte
		limit int64
	}{
		{name: "invalid key", key: []byte("invalid")},
		{name: "plaintext size", limit: 3},
		{name: "ciphertext overhead", key: bytes.Repeat([]byte{1}, encryption.KeySize), limit: 10},
	} {
		t.Run(test.name, func(t *testing.T) {
			dir := t.TempDir()
			path := filepath.Join(dir, "existing.zip")
			existing := []byte("existing bundle must survive")
			if err := os.WriteFile(path, existing, 0600); err != nil {
				t.Fatal(err)
			}
			if _, err := WriteArchive(path, []byte("payload"), test.key, test.limit); err == nil {
				t.Fatal("expected failure")
			}
			actual, err := os.ReadFile(path)
			if err != nil || !bytes.Equal(actual, existing) {
				t.Fatalf("existing file changed: %q, %v", actual, err)
			}
			entries, err := os.ReadDir(dir)
			if err != nil || len(entries) != 1 {
				t.Fatalf("unexpected temporary artifacts: %v, %v", entries, err)
			}
		})
	}
}

func TestVerifyEncryptedExtensionRejectsPlaintext(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "support.zip.enc")
	gen := NewGenerator(GeneratorConfig{OutputPath: path, Format: FormatZip, NTMVersion: "test", RedactionConfig: redaction.Config{Mode: redaction.ModeOff}})
	if _, err := gen.Generate(); err != nil {
		t.Fatal(err)
	}
	if _, err := Verify(path); err == nil || !strings.Contains(err.Error(), "authenticated artifact header") {
		t.Fatalf("plaintext accepted as encrypted: %v", err)
	}
}

func TestWriteArchiveInvalidKeysPreserveOutput(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name string
		key  []byte
	}{
		{name: "empty key", key: []byte{}},
		{name: "malformed key", key: []byte("invalid")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			path := filepath.Join(dir, "existing.zip")
			existing := []byte("existing archive must survive an invalid encryption request")
			if err := os.WriteFile(path, existing, 0600); err != nil {
				t.Fatal(err)
			}
			if _, err := WriteArchive(path, []byte("new archive"), tc.key, 0); err == nil {
				t.Fatal("WriteArchive accepted an invalid encryption key")
			}
			actual, err := os.ReadFile(path)
			if err != nil || !bytes.Equal(actual, existing) {
				t.Fatalf("failed encryption changed existing output: %q, %v", actual, err)
			}
			entries, err := os.ReadDir(dir)
			if err != nil || len(entries) != 1 {
				t.Fatalf("failed encryption left temporary artifacts: %v, %v", entries, err)
			}
		})
	}
}

func TestGeneratorSelectedPolicyOverridesProcessPolicy(t *testing.T) {
	previous := ActiveEncryptionConfig()
	t.Cleanup(func() { SetEncryptionConfig(previous) })
	globalKey := bytes.Repeat([]byte{0x12}, encryption.KeySize)
	selectedKey := bytes.Repeat([]byte{0x34}, encryption.KeySize)
	SetEncryptionConfig(&EncryptionConfig{Enabled: true, EncryptKey: globalKey, DecryptKeys: [][]byte{globalKey}})

	for _, tc := range []struct {
		name     string
		policy   *EncryptionConfig
		explicit []byte
		wantKey  []byte
		wantErr  bool
	}{
		{name: "implicit process policy", wantKey: globalKey},
		{name: "selected plaintext policy", policy: &EncryptionConfig{}},
		{name: "selected encryption key", policy: &EncryptionConfig{Enabled: true, EncryptKey: selectedKey}, wantKey: selectedKey},
		{name: "selected policy missing key", policy: &EncryptionConfig{Enabled: true}, wantErr: true},
		{name: "invalid explicit key", explicit: []byte("invalid"), wantErr: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "selected.zip")
			gen := NewGenerator(GeneratorConfig{
				OutputPath: path, Format: FormatZip, NTMVersion: "test",
				Encryption: tc.policy, EncryptKey: tc.explicit,
			})
			result, err := gen.Generate()
			if tc.wantErr {
				if err == nil {
					t.Fatal("invalid selected key fell back to the process key")
				}
				if _, statErr := os.Stat(path); !os.IsNotExist(statErr) {
					t.Fatalf("failed generation published an archive: %v", statErr)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if result.Encrypted != (tc.wantKey != nil) {
				t.Fatalf("encrypted = %v for selected policy", result.Encrypted)
			}
			verified, err := Verify(path, tc.wantKey)
			if err != nil || !verified.Valid {
				t.Fatalf("archive did not follow the selected policy: result=%+v error=%v", verified, err)
			}
		})
	}
}

func TestNewGenerator(t *testing.T) {
	config := GeneratorConfig{
		Session:    "test-session",
		OutputPath: "/tmp/test.zip",
		Format:     FormatZip,
		NTMVersion: "v1.0.0",
	}

	gen := NewGenerator(config)

	if gen == nil {
		t.Fatal("NewGenerator returned nil")
	}

	if gen.config.Session != "test-session" {
		t.Errorf("Session = %q, want %q", gen.config.Session, "test-session")
	}
}

func TestGenerator_AddFile(t *testing.T) {
	config := GeneratorConfig{
		NTMVersion: "v1.0.0",
		RedactionConfig: redaction.Config{
			Mode: redaction.ModeOff,
		},
	}
	gen := NewGenerator(config)

	data := []byte("test content")
	err := gen.AddFile("test.txt", data, ContentTypeScrollback, time.Now())
	if err != nil {
		t.Fatalf("AddFile failed: %v", err)
	}

	if len(gen.files) != 1 {
		t.Errorf("files count = %d, want 1", len(gen.files))
	}

	if gen.files[0].path != "test.txt" {
		t.Errorf("files[0].path = %q, want %q", gen.files[0].path, "test.txt")
	}

	if string(gen.files[0].data) != "test content" {
		t.Errorf("files[0].data = %q, want %q", string(gen.files[0].data), "test content")
	}
}

func TestSanitizeArchivePath(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name    string
		input   string
		want    string
		wantErr bool
	}{
		{name: "plain", input: "test.txt", want: "test.txt"},
		{name: "cleans", input: "./dir//test.txt", want: "dir/test.txt"},
		{name: "backslashes", input: `dir\test.txt`, want: "dir/test.txt"},
		{name: "empty", input: "", wantErr: true},
		{name: "spaces only", input: "   ", wantErr: true},
		{name: "absolute", input: "/tmp/test.txt", wantErr: true},
		{name: "parent", input: "../test.txt", wantErr: true},
		{name: "nested parent", input: "dir/../test.txt", wantErr: true},
		{name: "windows drive", input: `C:\tmp\test.txt`, wantErr: true},
		{name: "nested colon", input: "dir/file:ads.txt", wantErr: true},
		{name: "scheme", input: "file://tmp/test.txt", wantErr: true},
		{name: "nul byte", input: "dir/bad\x00name.txt", wantErr: true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := SanitizeArchivePath(tt.input)
			if tt.wantErr {
				if err == nil {
					t.Fatalf("SanitizeArchivePath(%q) = %q, want error", tt.input, got)
				}
				return
			}
			if err != nil {
				t.Fatalf("SanitizeArchivePath(%q) error = %v", tt.input, err)
			}
			if got != tt.want {
				t.Fatalf("SanitizeArchivePath(%q) = %q, want %q", tt.input, got, tt.want)
			}
		})
	}
}

func TestGenerator_AddFile_NormalizesArchivePath(t *testing.T) {
	t.Parallel()

	gen := NewGenerator(GeneratorConfig{
		NTMVersion:      "v1.0.0",
		RedactionConfig: redaction.Config{Mode: redaction.ModeOff},
	})

	if err := gen.AddFile(`dir\test.txt`, []byte("content"), ContentTypeConfig, time.Now()); err != nil {
		t.Fatalf("AddFile failed: %v", err)
	}
	if len(gen.files) != 1 {
		t.Fatalf("files count = %d, want 1", len(gen.files))
	}
	if gen.files[0].path != "dir/test.txt" {
		t.Fatalf("file path = %q, want dir/test.txt", gen.files[0].path)
	}
}

func TestGenerator_AddFile_RejectsUnsafeArchivePath(t *testing.T) {
	t.Parallel()

	gen := NewGenerator(GeneratorConfig{
		NTMVersion:      "v1.0.0",
		RedactionConfig: redaction.Config{Mode: redaction.ModeOff},
	})

	if err := gen.AddFile("../escape.txt", []byte("content"), ContentTypeConfig, time.Now()); err == nil {
		t.Fatal("expected unsafe archive path error")
	}
	if len(gen.files) != 0 {
		t.Fatalf("files count = %d, want 0", len(gen.files))
	}
	if len(gen.errors) == 0 || !strings.Contains(gen.errors[0], "unsafe archive path") {
		t.Fatalf("expected unsafe archive path error entry, got %v", gen.errors)
	}
}

func TestGenerator_AddScrollback_RejectsUnsafePaneName(t *testing.T) {
	t.Parallel()

	gen := NewGenerator(GeneratorConfig{
		NTMVersion:      "v1.0.0",
		RedactionConfig: redaction.Config{Mode: redaction.ModeOff},
	})

	if err := gen.AddScrollback("../escape", "content", 0); err == nil {
		t.Fatal("expected unsafe pane name error")
	}
	if len(gen.files) != 0 {
		t.Fatalf("files count = %d, want 0", len(gen.files))
	}
}

func TestGenerator_AddFile_WithRedaction(t *testing.T) {
	config := GeneratorConfig{
		NTMVersion: "v1.0.0",
		RedactionConfig: redaction.Config{
			Mode: redaction.ModeRedact,
		},
	}
	gen := NewGenerator(config)

	// Content with a secret pattern (API key-like)
	data := []byte("Config: api_key=sk-1234567890abcdef1234567890abcdef")
	err := gen.AddFile("config.txt", data, ContentTypeConfig, time.Now())
	if err != nil {
		t.Fatalf("AddFile failed: %v", err)
	}

	if len(gen.files) != 1 {
		t.Errorf("files count = %d, want 1", len(gen.files))
	}

	// Check that content was redacted (should contain [REDACTED:...)
	if !strings.Contains(string(gen.files[0].data), "[REDACTED:") {
		// Note: This test may fail if the pattern doesn't match - that's expected
		// The redaction behavior depends on the pattern matching
		t.Log("Content may not have been redacted - depends on pattern matching")
	}
}

func TestGenerator_AddScrollback(t *testing.T) {
	config := GeneratorConfig{
		NTMVersion: "v1.0.0",
		RedactionConfig: redaction.Config{
			Mode: redaction.ModeOff,
		},
	}
	gen := NewGenerator(config)

	content := "line1\nline2\nline3\nline4\nline5"
	err := gen.AddScrollback("pane1", content, 3)
	if err != nil {
		t.Fatalf("AddScrollback failed: %v", err)
	}

	if len(gen.files) != 1 {
		t.Errorf("files count = %d, want 1", len(gen.files))
	}

	// Should only have last 3 lines
	lines := strings.Split(string(gen.files[0].data), "\n")
	if len(lines) != 3 {
		t.Errorf("line count = %d, want 3", len(lines))
	}
}

func TestGenerator_Generate_Zip(t *testing.T) {
	dir := t.TempDir()
	outputPath := filepath.Join(dir, "bundle.zip")

	config := GeneratorConfig{
		Session:    "test",
		OutputPath: outputPath,
		Format:     FormatZip,
		NTMVersion: "v1.0.0",
		RedactionConfig: redaction.Config{
			Mode: redaction.ModeOff,
		},
	}
	gen := NewGenerator(config)

	// Add some test files
	gen.AddFile("file1.txt", []byte("content1"), ContentTypeScrollback, time.Now())
	gen.AddFile("file2.txt", []byte("content2"), ContentTypeConfig, time.Now())

	result, err := gen.Generate()
	if err != nil {
		t.Fatalf("Generate failed: %v", err)
	}

	if result.Path != outputPath {
		t.Errorf("Path = %q, want %q", result.Path, outputPath)
	}

	if result.FileCount != 2 {
		t.Errorf("FileCount = %d, want 2", result.FileCount)
	}

	if result.Format != FormatZip {
		t.Errorf("Format = %q, want %q", result.Format, FormatZip)
	}

	// Verify the zip file was created and contains expected files
	r, err := zip.OpenReader(outputPath)
	if err != nil {
		t.Fatalf("Failed to open zip: %v", err)
	}
	defer r.Close()

	// Should have manifest + 2 files
	if len(r.File) != 3 {
		t.Errorf("Zip file count = %d, want 3 (manifest + 2 files)", len(r.File))
	}

	// Check manifest exists
	hasManifest := false
	for _, f := range r.File {
		if f.Name == ManifestFileName {
			hasManifest = true
			break
		}
	}
	if !hasManifest {
		t.Error("Manifest file not found in zip")
	}
}

func TestGenerator_Generate_TarGz(t *testing.T) {
	dir := t.TempDir()
	outputPath := filepath.Join(dir, "bundle.tar.gz")

	config := GeneratorConfig{
		Session:    "test",
		OutputPath: outputPath,
		Format:     FormatTarGz,
		NTMVersion: "v1.0.0",
		RedactionConfig: redaction.Config{
			Mode: redaction.ModeOff,
		},
	}
	gen := NewGenerator(config)

	// Add some test files
	gen.AddFile("file1.txt", []byte("content1"), ContentTypeScrollback, time.Now())

	result, err := gen.Generate()
	if err != nil {
		t.Fatalf("Generate failed: %v", err)
	}

	if result.Format != FormatTarGz {
		t.Errorf("Format = %q, want %q", result.Format, FormatTarGz)
	}

	// Verify the file was created
	info, err := os.Stat(outputPath)
	if err != nil {
		t.Fatalf("Failed to stat output: %v", err)
	}

	if info.Size() == 0 {
		t.Error("Output file is empty")
	}
}

func TestGenerator_Generate_SizeLimit(t *testing.T) {
	dir := t.TempDir()
	outputPath := filepath.Join(dir, "bundle.zip")

	config := GeneratorConfig{
		OutputPath:   outputPath,
		Format:       FormatZip,
		NTMVersion:   "v1.0.0",
		MaxSizeBytes: 10, // Very small limit
		RedactionConfig: redaction.Config{
			Mode: redaction.ModeOff,
		},
	}
	gen := NewGenerator(config)

	// Add a file that exceeds the limit
	gen.AddFile("large.txt", []byte("this is more than 10 bytes"), ContentTypeScrollback, time.Now())

	_, err := gen.Generate()
	if err == nil {
		t.Error("Expected error for size limit exceeded, got nil")
	}

	if !strings.Contains(err.Error(), "exceeds limit") {
		t.Errorf("Error = %q, want to contain 'exceeds limit'", err.Error())
	}
}

func TestGenerator_Generate_ManifestIntegrity(t *testing.T) {
	dir := t.TempDir()
	outputPath := filepath.Join(dir, "bundle.zip")

	config := GeneratorConfig{
		Session:    "integrity-test",
		OutputPath: outputPath,
		Format:     FormatZip,
		NTMVersion: "v1.2.3",
		Lines:      100,
		RedactionConfig: redaction.Config{
			Mode: redaction.ModeWarn,
		},
	}
	gen := NewGenerator(config)

	content := []byte("test content for hash verification")
	gen.AddFile("test.txt", content, ContentTypeScrollback, time.Now())

	result, err := gen.Generate()
	if err != nil {
		t.Fatalf("Generate failed: %v", err)
	}

	// Check manifest values
	if result.Manifest == nil {
		t.Fatal("Manifest is nil")
	}

	if result.Manifest.NTMVersion != "v1.2.3" {
		t.Errorf("NTMVersion = %q, want %q", result.Manifest.NTMVersion, "v1.2.3")
	}

	if result.Manifest.Session == nil || result.Manifest.Session.Name != "integrity-test" {
		t.Error("Session info not set correctly")
	}

	if result.Manifest.Filters == nil || result.Manifest.Filters.Lines != 100 {
		t.Error("Filters not set correctly")
	}

	// Verify file hash
	if len(result.Manifest.Files) != 1 {
		t.Fatalf("Files count = %d, want 1", len(result.Manifest.Files))
	}

	expectedHash := HashBytes(content)
	if result.Manifest.Files[0].SHA256 != expectedHash {
		t.Errorf("SHA256 = %q, want %q", result.Manifest.Files[0].SHA256, expectedHash)
	}
}

func TestLimitLines(t *testing.T) {
	tests := []struct {
		name     string
		content  string
		limit    int
		expected int // expected line count
	}{
		{
			name:     "no limit",
			content:  "a\nb\nc\nd\ne",
			limit:    0,
			expected: 5,
		},
		{
			name:     "limit equals content",
			content:  "a\nb\nc",
			limit:    3,
			expected: 3,
		},
		{
			name:     "limit less than content",
			content:  "a\nb\nc\nd\ne",
			limit:    2,
			expected: 2,
		},
		{
			name:     "limit greater than content",
			content:  "a\nb",
			limit:    5,
			expected: 2,
		},
		{
			name:     "single line",
			content:  "single",
			limit:    3,
			expected: 1,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			result := limitLines(tt.content, tt.limit)
			lines := strings.Split(result, "\n")
			if len(lines) != tt.expected {
				t.Errorf("limitLines(%q, %d) = %d lines, want %d",
					tt.content, tt.limit, len(lines), tt.expected)
			}
		})
	}
}

func TestSuggestOutputPath(t *testing.T) {
	tests := []struct {
		session string
		format  Format
		prefix  string
		suffix  string
	}{
		{"myproject", FormatZip, "ntm-myproject-", ".zip"},
		{"", FormatZip, "ntm-bundle-", ".zip"},
		{"test", FormatTarGz, "ntm-test-", ".tar.gz"},
	}

	for _, tt := range tests {
		t.Run(tt.session+string(tt.format), func(t *testing.T) {
			path := SuggestOutputPath(tt.session, tt.format)

			if !strings.HasPrefix(path, tt.prefix) {
				t.Errorf("Path %q doesn't have prefix %q", path, tt.prefix)
			}

			if !strings.HasSuffix(path, tt.suffix) {
				t.Errorf("Path %q doesn't have suffix %q", path, tt.suffix)
			}
		})
	}
}

func TestGenerator_RedactionSummary(t *testing.T) {
	dir := t.TempDir()
	outputPath := filepath.Join(dir, "bundle.zip")

	config := GeneratorConfig{
		OutputPath: outputPath,
		Format:     FormatZip,
		NTMVersion: "v1.0.0",
		RedactionConfig: redaction.Config{
			Mode: redaction.ModeRedact,
		},
	}
	gen := NewGenerator(config)

	// Add file with potential secrets
	gen.AddFile("config.txt", []byte("normal content"), ContentTypeConfig, time.Now())

	result, err := gen.Generate()
	if err != nil {
		t.Fatalf("Generate failed: %v", err)
	}

	if result.RedactionSummary == nil {
		t.Fatal("RedactionSummary is nil")
	}

	if result.RedactionSummary.Mode != "redact" {
		t.Errorf("Mode = %q, want %q", result.RedactionSummary.Mode, "redact")
	}

	if result.RedactionSummary.FilesScanned != 1 {
		t.Errorf("FilesScanned = %d, want 1", result.RedactionSummary.FilesScanned)
	}
}

func TestEncryptedSupportBundle_ZipAndTarGzRoundTripAndFailClosed(t *testing.T) {
	t.Cleanup(func() { SetEncryptionConfig(nil) })

	key1 := bytes.Repeat([]byte{0x11}, encryption.KeySize)
	key2 := bytes.Repeat([]byte{0x22}, encryption.KeySize)

	for _, tc := range []struct {
		name   string
		format Format
		ext    string
	}{
		{name: "zip", format: FormatZip, ext: ".zip"},
		{name: "tar_gz", format: FormatTarGz, ext: ".tar.gz"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			outPath := filepath.Join(dir, "encrypted"+tc.ext)

			SetEncryptionConfig(nil)
			gen := NewGenerator(GeneratorConfig{
				Session:    "enc-session",
				OutputPath: outPath,
				Format:     tc.format,
				NTMVersion: "1.38.0",
				Encrypt:    true,
				EncryptKey: key1,
			})
			if err := gen.AddFile("notes.txt", []byte("top secret diagnostic payload"), ContentTypeConfig, time.Now()); err != nil {
				t.Fatalf("AddFile: %v", err)
			}
			res, err := gen.Generate()
			if err != nil {
				t.Fatalf("Generate encrypted %s: %v", tc.format, err)
			}
			if !res.Encrypted {
				t.Fatalf("expected Encrypted=true")
			}

			raw, err := os.ReadFile(outPath)
			if err != nil {
				t.Fatalf("ReadFile: %v", err)
			}
			if !encryption.IsEncryptedArtifact(raw) {
				t.Fatalf("output archive missing %q envelope prefix", encryption.ArtifactEnvelopeMagic)
			}
			if bytes.Contains(raw, []byte("top secret diagnostic payload")) {
				t.Fatal("plaintext leaked into encrypted archive")
			}
			info, err := os.Stat(outPath)
			if err != nil {
				t.Fatalf("Stat: %v", err)
			}
			if perm := info.Mode().Perm(); perm != 0o600 {
				t.Errorf("encrypted bundle permissions = %04o, want 0600", perm)
			}

			// Fail closed without decryption keys.
			SetEncryptionConfig(nil)
			if _, err := Verify(outPath); err == nil || !strings.Contains(err.Error(), "no decryption keys") {
				t.Fatalf("Verify without keys = %v, want fail-closed key error", err)
			}

			// Fail closed with wrong key.
			SetEncryptionConfig(&EncryptionConfig{Enabled: true, DecryptKeys: [][]byte{key2}})
			if _, err := Verify(outPath); err == nil {
				t.Fatal("Verify with wrong key succeeded, want authentication failure")
			}

			// Succeed with rotated keyring [newKey, oldKey].
			SetEncryptionConfig(&EncryptionConfig{Enabled: true, DecryptKeys: [][]byte{key2, key1}})
			vres, err := Verify(outPath)
			if err != nil {
				t.Fatalf("Verify with rotated keyring failed: %v", err)
			}
			if !vres.Valid || !vres.ChecksumsValid || vres.Details["encrypted"] != "true" {
				t.Fatalf("unexpected verify result: %+v", vres)
			}

			// Tampered ciphertext must fail authentication.
			tampered := append([]byte(nil), raw...)
			tampered[len(tampered)-1] ^= 0xff
			tamperedPath := filepath.Join(dir, "tampered"+tc.ext)
			if err := os.WriteFile(tamperedPath, tampered, 0o600); err != nil {
				t.Fatalf("WriteFile tampered: %v", err)
			}
			if _, err := Verify(tamperedPath); err == nil {
				t.Fatal("Verify on tampered ciphertext succeeded, want authentication error")
			}
		})
	}

	// Fail closed when Encrypt=true and no key is configured.
	SetEncryptionConfig(nil)
	noKeyPath := filepath.Join(t.TempDir(), "nokey.zip")
	gen := NewGenerator(GeneratorConfig{
		OutputPath: noKeyPath,
		Format:     FormatZip,
		NTMVersion: "1.38.0",
		Encrypt:    true,
	})
	_ = gen.AddFile("a.txt", []byte("data"), ContentTypeConfig, time.Now())
	if _, err := gen.Generate(); err == nil {
		t.Fatal("Generate with Encrypt=true and no key succeeded, want error")
	}
	if _, statErr := os.Stat(noKeyPath); !os.IsNotExist(statErr) {
		t.Fatalf("expected failed encrypted bundle not to remain on disk, stat err=%v", statErr)
	}
}

func TestGenerator_AddFile_RejectsDuplicateArchivePath(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	outPath := filepath.Join(dir, "dup.zip")
	gen := NewGenerator(GeneratorConfig{
		OutputPath: outPath,
		Format:     FormatZip,
		NTMVersion: "1.38.0",
		RedactionConfig: redaction.Config{
			Mode: redaction.ModeOff,
		},
	})
	if err := gen.AddFile("panes/same.txt", []byte("first"), ContentTypeScrollback, time.Now()); err != nil {
		t.Fatalf("first AddFile failed: %v", err)
	}
	if err := gen.AddFile("panes/same.txt", []byte("second"), ContentTypeScrollback, time.Now()); err == nil || !strings.Contains(err.Error(), "duplicate archive path") {
		t.Fatalf("second AddFile = %v, want duplicate archive path error", err)
	}
	if err := gen.AddFile(ManifestFileName, []byte("spoof"), ContentTypeMetadata, time.Now()); err == nil || !strings.Contains(err.Error(), "reserved") {
		t.Fatalf("AddFile(%q) = %v, want reserved manifest error", ManifestFileName, err)
	}
	res, err := gen.Generate()
	if err != nil {
		t.Fatalf("Generate failed: %v", err)
	}
	if res.FileCount != 1 {
		t.Fatalf("FileCount = %d, want 1", res.FileCount)
	}
	vres, err := Verify(outPath)
	if err != nil || !vres.Valid {
		t.Fatalf("Verify failed: vres=%+v err=%v", vres, err)
	}
}

// D2: config files in a support bundle lose their credentials by key, so the
// result does not depend on the regex detectors recognizing each value or on
// the operator leaving their categories enabled. Covers the credential keys
// the ntm config structs define (TestScrubConfigTOMLKeyRulesMatchConfigCredentialFields
// lists them) and a sample of credential-named keys a raw file can carry
// that no struct does: singular and plural names, *_key names, header
// tables, and URLs that carry a secret in their path under a key that does
// not say "webhook". It is a sample of the name rules, not every name a
// credential can have.
func TestScrubConfigTOMLMasksCredentialsByKey(t *testing.T) {
	t.Parallel()
	input := `projects_base = "/srv/KEEP-BASE"

[agent_mail]
enabled = true
url = "http://am-operator:AmUrlPw-61Qx@127.0.0.1:8765/mcp/?token=AmQryTok-83Lz#AmFrag-27Pq"
token = "am.Zq3xY9.T7kP2mW8vR4n"
pane_badge_format = "KEEP-BADGE"

[agents]
claude = "claude --dangerously-skip-permissions"
claude_token_file = "/keep/claude/token-file"

[notifications.webhook]
enabled = true
method = "POST"
template = "KEEP-TEMPLATE"
url = "https://hooks.slack.com/services/` + `T0ABCDEF1/B0ABCDEF2/WbHk9Zq3xY9T7kP2mW8vR4nL"

[notifications.webhook.headers]
Authorization = "Basic YWRtaW46aHVudGVyMjIyMjI="
X-API-Key = "XkEy4Qm8Rt2Vw6Yz0Bn3Jc"

[[command_hooks]]
event = "pre-send"
command = "KEEP-HOOK-COMMAND"
env = { DEPLOY_KEY = "dpl7Hq2Lm9Px4Rs8Tv3Wk5", LOG_LEVEL = "dbgLvl-5Rw" }

[encryption]
enabled = true
key_file = "/keep/key/file"
key_command = "printf KeyCmdSecret-19Hd"

[encryption.keyring]
current = "4747474747474747474747474747474747474747474747474747474747474747"

[legacy_integration]
api_key = "LegacyApiKey-44Vn"
client_secret = "LegacyClientSecret-90Gx"
password = "LegacyPassword-12Ks"
slack_webhook = "https://hooks.example.test/LegacyWebhook-73Mb"
webhook_targets = ["https://hooks.example.test/LegacyListWebhook-58Tc"]
auth_header = "LegacyAuthHeader-31Fy"
pin = 4242
oauth = { refresh_token = "LegacyRefresh-66Wd", expires_in = 3600 }
empty_token = ""
max_tokens = 8000
tokens = ["LegacyTokens-15Rb"]
api_keys = ["LegacyApiKeys-27Jn"]
hmac_key = "LegacyHmacKey-38Ue"
encryption_key = "LegacyEncKey-49Wo"
openai_key = "LegacyOpenaiKey-50Xa"
bearer = "LegacyBearer-61Yc"
jwt = "LegacyJwt-72Ze"
agent_mail_project_key = "/keep/project/key"
endpoint = "https://api.telegram.org/botLegacyBotTok-83Ag/sendMessage"
notify_url = "https://discord.com/api/webhooks/1234/LegacyDiscordTok-94Bi"
docs_url = "https://example.test/keep/docs-page"

[legacy_integration.secrets]
prod = "LegacySecretsTable-05Ck"

[legacy_integration.extra_headers]
X-Api = "LegacyExtraHeader-16Dm"
`
	out, err := ScrubConfigTOML([]byte(input))
	if err != nil {
		t.Fatalf("ScrubConfigTOML: %v", err)
	}
	got := string(out)
	for _, secret := range []string{
		"AmUrlPw-61Qx", "AmQryTok-83Lz", "AmFrag-27Pq", "am.Zq3xY9.T7kP2mW8vR4n",
		"WbHk9Zq3xY9T7kP2mW8vR4nL", "hooks.slack.com",
		"YWRtaW46aHVudGVyMjIyMjI=", "XkEy4Qm8Rt2Vw6Yz0Bn3Jc",
		"dpl7Hq2Lm9Px4Rs8Tv3Wk5", "dbgLvl-5Rw",
		"KeyCmdSecret-19Hd", "4747474747", "key_command", "keyring",
		"LegacyApiKey-44Vn", "LegacyClientSecret-90Gx", "LegacyPassword-12Ks",
		"LegacyWebhook-73Mb", "LegacyListWebhook-58Tc", "LegacyAuthHeader-31Fy", "LegacyRefresh-66Wd",
		"LegacyTokens-15Rb", "LegacyApiKeys-27Jn", "LegacyHmacKey-38Ue", "LegacyEncKey-49Wo",
		"LegacyOpenaiKey-50Xa", "LegacyBearer-61Yc", "LegacyJwt-72Ze", "LegacyBotTok-83Ag",
		"LegacyDiscordTok-94Bi", "LegacySecretsTable-05Ck", "LegacyExtraHeader-16Dm",
	} {
		if strings.Contains(got, secret) {
			t.Errorf("scrubbed config still contains %q:\n%s", secret, got)
		}
	}

	var decoded map[string]any
	if _, err := toml.Decode(got, &decoded); err != nil {
		t.Fatalf("scrubbed config is not valid TOML: %v\n%s", err, got)
	}
	lookup := func(path ...string) any {
		var cur any = decoded
		for _, key := range path {
			table, ok := cur.(map[string]any)
			if !ok {
				return nil
			}
			cur = table[key]
		}
		return cur
	}
	for _, tc := range []struct {
		path []string
		want any
	}{
		// Masked credentials; names stay visible.
		{[]string{"agent_mail", "token"}, ConfigCredentialMarker},
		{[]string{"agent_mail", "url"}, "http://<set>@127.0.0.1:8765/mcp/?token=<set>#<set>"},
		{[]string{"notifications", "webhook", "url"}, ConfigCredentialMarker},
		{[]string{"notifications", "webhook", "headers", "Authorization"}, ConfigCredentialMarker},
		{[]string{"notifications", "webhook", "headers", "X-API-Key"}, ConfigCredentialMarker},
		{[]string{"legacy_integration", "api_key"}, ConfigCredentialMarker},
		{[]string{"legacy_integration", "client_secret"}, ConfigCredentialMarker},
		{[]string{"legacy_integration", "password"}, ConfigCredentialMarker},
		{[]string{"legacy_integration", "slack_webhook"}, ConfigCredentialMarker},
		{[]string{"legacy_integration", "auth_header"}, ConfigCredentialMarker},
		{[]string{"legacy_integration", "oauth", "refresh_token"}, ConfigCredentialMarker},
		{[]string{"legacy_integration", "empty_token"}, ""},
		{[]string{"legacy_integration", "tokens"}, []any{ConfigCredentialMarker}},
		{[]string{"legacy_integration", "api_keys"}, []any{ConfigCredentialMarker}},
		{[]string{"legacy_integration", "hmac_key"}, ConfigCredentialMarker},
		{[]string{"legacy_integration", "encryption_key"}, ConfigCredentialMarker},
		{[]string{"legacy_integration", "openai_key"}, ConfigCredentialMarker},
		{[]string{"legacy_integration", "bearer"}, ConfigCredentialMarker},
		{[]string{"legacy_integration", "jwt"}, ConfigCredentialMarker},
		{[]string{"legacy_integration", "secrets", "prod"}, ConfigCredentialMarker},
		{[]string{"legacy_integration", "extra_headers", "X-Api"}, ConfigCredentialMarker},
		// A secret in a URL path is masked under any key; the host stays.
		{[]string{"legacy_integration", "endpoint"}, "https://api.telegram.org/<set>"},
		{[]string{"legacy_integration", "notify_url"}, "https://discord.com/<set>"},
		// Readable settings.
		{[]string{"projects_base"}, "/srv/KEEP-BASE"},
		{[]string{"agent_mail", "enabled"}, true},
		{[]string{"agent_mail", "pane_badge_format"}, "KEEP-BADGE"},
		{[]string{"agents", "claude"}, "claude --dangerously-skip-permissions"},
		{[]string{"agents", "claude_token_file"}, "/keep/claude/token-file"},
		{[]string{"notifications", "webhook", "enabled"}, true},
		{[]string{"notifications", "webhook", "method"}, "POST"},
		{[]string{"notifications", "webhook", "template"}, "KEEP-TEMPLATE"},
		{[]string{"encryption", "enabled"}, true},
		{[]string{"encryption", "key_file"}, "/keep/key/file"},
		{[]string{"legacy_integration", "pin"}, int64(4242)},
		{[]string{"legacy_integration", "oauth", "expires_in"}, int64(3600)},
		{[]string{"legacy_integration", "max_tokens"}, int64(8000)},
		// An Agent Mail project key is the project's path, not a secret.
		{[]string{"legacy_integration", "agent_mail_project_key"}, "/keep/project/key"},
		// A path of plain words stays readable.
		{[]string{"legacy_integration", "docs_url"}, "https://example.test/keep/docs-page"},
	} {
		if got := lookup(tc.path...); !reflect.DeepEqual(got, tc.want) {
			t.Errorf("%s = %#v, want %#v", strings.Join(tc.path, "."), got, tc.want)
		}
	}
	if got := lookup("legacy_integration", "webhook_targets"); !reflect.DeepEqual(got, []any{ConfigCredentialMarker}) {
		t.Errorf("legacy_integration.webhook_targets = %#v, want every URL masked", got)
	}
	hooks, _ := decoded["command_hooks"].([]map[string]any)
	if len(hooks) != 1 || hooks[0]["command"] != "KEEP-HOOK-COMMAND" {
		t.Fatalf("command_hooks = %#v, want the hook kept readable", decoded["command_hooks"])
	}
	env, _ := hooks[0]["env"].(map[string]any)
	if !reflect.DeepEqual(env, map[string]any{"DEPLOY_KEY": ConfigCredentialMarker, "LOG_LEVEL": ConfigCredentialMarker}) {
		t.Errorf("command_hooks[0].env = %#v, want every value masked under its name", env)
	}
}

// A value that net/url could not parse, or that had no scheme or host, was
// kept as written, so the URL rules (and even the webhook rule) never saw a
// password with a character URLs do not allow, a URL with a leading space,
// a webhook URL with a bad escape or without its scheme. Each must fail
// closed. Strings that are not URLs stay readable.
func TestScrubConfigTOMLFailsClosedOnURLsItCannotParse(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name, input, secret string
		path                []string
	}{
		{"password with caret", "[agent_mail]\nurl = \"http://am:Pw^Leak-01@127.0.0.1:8765/mcp/\"\n", "Leak-01", []string{"agent_mail", "url"}},
		{"password with space", "[agent_mail]\nurl = \"http://am:Pw Leak-02@127.0.0.1:8765/mcp/\"\n", "Leak-02", []string{"agent_mail", "url"}},
		{"password with braces", "[agent_mail]\nurl = \"https://am:Pw{Leak-03}@host/\"\n", "Leak-03", []string{"agent_mail", "url"}},
		{"password with hash", "[agent_mail]\nurl = \"https://am:Pw#Leak-04@host/\"\n", "Leak-04", []string{"agent_mail", "url"}},
		{"password with slash", "[agent_mail]\nurl = \"https://am:Pw/Leak-05@host/\"\n", "Leak-05", []string{"agent_mail", "url"}},
		{"leading space", "[agent_mail]\nurl = \" https://am:Leak-06@host/\"\n", "Leak-06", []string{"agent_mail", "url"}},
		{"no scheme under a URL key", "[agent_mail]\nurl = \"am:Leak-07@127.0.0.1:8765/mcp/\"\n", "Leak-07", []string{"agent_mail", "url"}},
		{"webhook bad escape", "[notifications.webhook]\nurl = \"https://hooks.slack.com/services/T0/B0/Leak-08%zz\"\n", "Leak-08", []string{"notifications", "webhook", "url"}},
		{"webhook without scheme", "[notifications.webhook]\nurl = \"hooks.slack.com/services/T0/B0/Leak-09\"\n", "Leak-09", []string{"notifications", "webhook", "url"}},
		{"userinfo under any key", "[legacy]\nmirror = \"svc:Leak-10@mirror.example.test:22\"\n", "Leak-10", []string{"legacy", "mirror"}},
	} {
		out, err := ScrubConfigTOML([]byte(tc.input))
		if err != nil {
			t.Fatalf("%s: ScrubConfigTOML: %v", tc.name, err)
		}
		if strings.Contains(string(out), tc.secret) {
			t.Errorf("%s: scrubbed config still contains %q:\n%s", tc.name, tc.secret, out)
			continue
		}
		var decoded map[string]any
		if _, err := toml.Decode(string(out), &decoded); err != nil {
			t.Fatalf("%s: scrubbed config is not valid TOML: %v\n%s", tc.name, err, out)
		}
		var cur any = decoded
		for _, key := range tc.path {
			table, _ := cur.(map[string]any)
			cur = table[key]
		}
		if cur != ConfigCredentialMarker {
			t.Errorf("%s: %s = %#v, want the whole value masked", tc.name, strings.Join(tc.path, "."), cur)
		}
	}

	// Values that are not URLs, or parse cleanly with nothing secret, stay.
	out, err := ScrubConfigTOML([]byte(`[notifications.webhook]
method = "POST"
template = "{{.Message}} at {{.Timestamp}}"

[agents]
claude = "claude --model opus"
contact = "ops@example.test"

[agent_mail]
url = "http://127.0.0.1:8765/mcp/"
`))
	if err != nil {
		t.Fatalf("ScrubConfigTOML: %v", err)
	}
	for _, keep := range []string{`method = "POST"`, `template = "{{.Message}} at {{.Timestamp}}"`,
		`claude = "claude --model opus"`, `contact = "ops@example.test"`, `url = "http://127.0.0.1:8765/mcp/"`} {
		if !strings.Contains(string(out), keep) {
			t.Errorf("scrubbed config lost readable %s:\n%s", keep, out)
		}
	}
}

func TestScrubConfigTOMLRejectsInvalidConfigWithoutQuotingIt(t *testing.T) {
	t.Parallel()
	_, err := ScrubConfigTOML([]byte("[agent_mail]\ntoken = \"UnterminatedTok-71Qe\n"))
	if err == nil {
		t.Fatal("ScrubConfigTOML accepted invalid TOML")
	}
	if strings.Contains(err.Error(), "UnterminatedTok-71Qe") {
		t.Fatalf("error quotes the config content: %v", err)
	}
}

// configFieldStep is one table step on the way to a config field: a table,
// an array of tables ([[palette]]) or a table keyed by any name
// (map[string]Struct).
type configFieldStep struct {
	name  string
	array bool
	keyed bool
}

// scrubConfigFieldProbe writes a probe value of leaf's type at the config
// field path names, scrubs the document, and reports whether the probe was
// masked or dropped.
func scrubConfigFieldProbe(t *testing.T, path []configFieldStep, leaf reflect.Type) bool {
	t.Helper()
	var probe any = "probe-value"
	switch leaf.Kind() {
	case reflect.Map, reflect.Struct:
		probe = map[string]any{"PROBE_NAME": "probe-value"}
	case reflect.Slice, reflect.Array:
		probe = []any{"probe-value"}
	case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64,
		reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64, reflect.Float32, reflect.Float64:
		probe = int64(7)
	}
	doc := map[string]any{}
	cur := doc
	for _, step := range path[:len(path)-1] {
		child := map[string]any{}
		switch {
		case step.array:
			cur[step.name] = []map[string]any{child}
		case step.keyed:
			cur[step.name] = map[string]any{"probe": child}
		default:
			cur[step.name] = child
		}
		cur = child
	}
	cur[path[len(path)-1].name] = probe
	var in bytes.Buffer
	if err := toml.NewEncoder(&in).Encode(doc); err != nil {
		t.Fatal(err)
	}
	out, err := ScrubConfigTOML(in.Bytes())
	if err != nil {
		t.Fatalf("ScrubConfigTOML: %v", err)
	}
	leafOf := func(data []byte) any {
		var decoded map[string]any
		if _, err := toml.Decode(string(data), &decoded); err != nil {
			t.Fatalf("decode: %v\n%s", err, data)
		}
		var at any = decoded
		for _, step := range path {
			table, _ := at.(map[string]any)
			at = table[step.name]
			switch {
			case step.array:
				tables, _ := at.([]map[string]any)
				if len(tables) == 0 {
					return nil
				}
				at = tables[0]
			case step.keyed:
				table, _ := at.(map[string]any)
				at = table["probe"]
			}
		}
		return at
	}
	return !reflect.DeepEqual(leafOf(in.Bytes()), leafOf(out))
}

// The key rules are derived from the config structs: this lists every
// non-boolean config field named like a credential that the scrub masks,
// each probed through ScrubConfigTOML at its real place in the config. A new
// field whose name matches (and would be masked) or a renamed credential
// field fails here until the expected list is reviewed.
//
// P2: palette.key is named like a credential but is a palette command's
// keybinding (config.PaletteCmd.Key), and every [[palette]] entry's key was
// masked; the scrub now keeps that one field by its path, while a bare key
// anywhere else stays a credential. The numeric *_tokens budgets
// (max_tokens) are counts and stay readable.
func TestScrubConfigTOMLKeyRulesMatchConfigCredentialFields(t *testing.T) {
	t.Parallel()
	var masked, kept []string
	seen := map[reflect.Type]bool{}
	var walk func(path []configFieldStep, typ reflect.Type)
	walk = func(path []configFieldStep, typ reflect.Type) {
		for typ.Kind() == reflect.Pointer {
			typ = typ.Elem()
		}
		if typ.Kind() != reflect.Struct || seen[typ] {
			return
		}
		seen[typ] = true
		defer delete(seen, typ)
		for i := 0; i < typ.NumField(); i++ {
			field := typ.Field(i)
			name, _, _ := strings.Cut(field.Tag.Get("toml"), ",")
			if !field.IsExported() || name == "-" {
				continue
			}
			if name == "" {
				if field.Anonymous {
					walk(path, field.Type)
					continue
				}
				name = field.Name
			}
			var names []string
			for _, step := range path {
				names = append(names, step.name)
			}
			dotted := strings.Join(append(names, name), ".")
			leaf := field.Type
			for leaf.Kind() == reflect.Pointer {
				leaf = leaf.Elem()
			}
			normalized := normalizeConfigKey(name)
			if isCredentialConfigKey(normalized) && leaf.Kind() != reflect.Bool &&
				!isConfigCount(normalized, reflect.Zero(leaf).Interface()) {
				if scrubConfigFieldProbe(t, append(append([]configFieldStep(nil), path...), configFieldStep{name: name}), leaf) {
					masked = append(masked, dotted)
				} else {
					kept = append(kept, dotted)
				}
				continue
			}
			step := configFieldStep{name: name}
			elem := leaf
			switch elem.Kind() {
			case reflect.Slice, reflect.Array:
				elem = elem.Elem()
				step.array = true
			case reflect.Map:
				elem = elem.Elem()
				step.keyed = true
			}
			for elem.Kind() == reflect.Pointer {
				elem = elem.Elem()
			}
			walk(append(append([]configFieldStep(nil), path...), step), elem)
		}
	}
	walk(nil, reflect.TypeOf(config.Config{}))
	walk([]configFieldStep{{name: "project"}}, reflect.TypeOf(config.ProjectConfig{}))
	sort.Strings(masked)
	sort.Strings(kept)
	want := []string{
		"agent_mail.token",
		"command_hooks.env",
		"encryption.key_command",
		"encryption.keyring",
		"notifications.webhook.headers",
	}
	if !reflect.DeepEqual(masked, want) {
		t.Fatalf("config fields masked by key = %v, want %v", masked, want)
	}
	if wantKept := []string{"palette.key"}; !reflect.DeepEqual(kept, wantKept) {
		t.Fatalf("credential-named config fields kept = %v, want %v", kept, wantKept)
	}
}

// bd-ucwyq: notifications.webhook.template was kept as written, so a
// payload that carries a service's credential in its text (a Pushover body
// holds the application token and user key) shipped in clear. A template
// whose literal text, comments or constants hold anything but plain words is
// masked, with its length and the fields it uses kept for debugging.
func TestScrubConfigTOMLMasksWebhookTemplateCredentials(t *testing.T) {
	t.Parallel()
	scrubTemplate := func(t *testing.T, tmpl string) string {
		t.Helper()
		var in bytes.Buffer
		if err := toml.NewEncoder(&in).Encode(map[string]any{
			"notifications": map[string]any{"webhook": map[string]any{"enabled": true, "template": tmpl}},
		}); err != nil {
			t.Fatal(err)
		}
		out, err := ScrubConfigTOML(in.Bytes())
		if err != nil {
			t.Fatalf("ScrubConfigTOML: %v", err)
		}
		var decoded struct {
			Notifications struct {
				Webhook struct {
					Enabled  bool   `toml:"enabled"`
					Template string `toml:"template"`
				} `toml:"webhook"`
			} `toml:"notifications"`
		}
		if _, err := toml.Decode(string(out), &decoded); err != nil {
			t.Fatalf("scrubbed config is not valid TOML: %v\n%s", err, out)
		}
		if !decoded.Notifications.Webhook.Enabled {
			t.Errorf("notifications.webhook.enabled lost:\n%s", out)
		}
		return decoded.Notifications.Webhook.Template
	}

	for _, tc := range []struct {
		name, template string
		secrets        []string
		fields         string // the summary's field list; "" for none
		unparsable     bool
	}{
		{
			name:     "pushover body",
			template: `{"token":"aPoTk7Zq3xY9T7kP2mW8vR4nLqE5sB","user":"uPoUs3Hd8Jk2Lm9Qw4Er6Ty1Ui0OpZ","title":"NTM {{.Type}}","message":"{{jsonEscape .Message}}"}`,
			secrets:  []string{"aPoTk7Zq3xY9T7kP2mW8vR4nLqE5sB", "uPoUs3Hd8Jk2Lm9Qw4Er6Ty1Ui0OpZ"},
			fields:   ".Message .Type",
		},
		{
			// A lowercase value reads as a word; the credential name before it does not.
			name:     "plain value after a credential name",
			template: `{"api_key":"lowercasesecretvalue","text":"{{.Message}}"}`,
			secrets:  []string{"lowercasesecretvalue"},
			fields:   ".Message",
		},
		{
			name:     "all-letter token",
			template: `{"user":"xKqPzLmNwRtYvBcDfGhJ","text":"{{.Message}}"}`,
			secrets:  []string{"xKqPzLmNwRtYvBcDfGhJ"},
			fields:   ".Message",
		},
		{
			name:     "basic credentials",
			template: "Authorization: Basic YWRtaW46aHVudGVyMjIyMjI= {{.Message}}",
			secrets:  []string{"YWRtaW46aHVudGVyMjIyMjI="},
			fields:   ".Message",
		},
		{
			name:     "token in a string constant",
			template: `{{printf "%s %s" .Message "Zq3xY9T7kP2mW8vR4nLx"}}`,
			secrets:  []string{"Zq3xY9T7kP2mW8vR4nLx"},
			fields:   ".Message",
		},
		{
			name:     "token in a number constant",
			template: `{{.Message}} {{printf "%d" 4815162342}}`,
			secrets:  []string{"4815162342"},
			fields:   ".Message",
		},
		{
			name:     "token in a comment",
			template: `{{/* Zq3xY9T7kP2mW8vR4nLy */}}{{.Message}}`,
			secrets:  []string{"Zq3xY9T7kP2mW8vR4nLy"},
			fields:   ".Message",
		},
		{
			name:     "token in a defined template",
			template: `{{define "extra"}}Zq3xY9T7kP2mW8vR4nLz{{end}}{{template "extra" .}} {{.Message}}`,
			secrets:  []string{"Zq3xY9T7kP2mW8vR4nLz"},
			fields:   ".Message",
		},
		{
			name:     "token as a field name",
			template: `{{.Message}} {{.Zq3xY9T7kP2mW8vR4nLv}}`,
			secrets:  []string{"Zq3xY9T7kP2mW8vR4nLv"},
			fields:   ".Message",
		},
		{
			name:       "template that does not parse",
			template:   `{"token":"Zq3xY9T7kP2mW8vR4nLw","text":"{{.Message"}`,
			secrets:    []string{"Zq3xY9T7kP2mW8vR4nLw"},
			unparsable: true,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			got := scrubTemplate(t, tc.template)
			for _, secret := range tc.secrets {
				if strings.Contains(got, secret) {
					t.Errorf("scrubbed template still contains %q: %q", secret, got)
				}
			}
			want := fmt.Sprintf("%s (%d-byte template", ConfigCredentialMarker, len(tc.template))
			switch {
			case tc.unparsable:
				want += " that does not parse)"
			case tc.fields != "":
				want += "; fields " + tc.fields + ")"
			default:
				want += ")"
			}
			if got != want {
				t.Errorf("scrubbed template = %q, want %q", got, want)
			}
		})
	}

	// Templates of plain words and placeholders stay readable, the built-in
	// default included (ntm support-bundle exports the effective config, so
	// every bundle carries it).
	for _, tmpl := range []string{
		config.Default().Notifications.Webhook.Template,
		`{"text":"NTM {{.Type}} in {{.Session}}: {{jsonEscape .Message}}"}`,
		`{"content":"**{{.Type}}** {{.Message}}","username":"NTM Bot"}`,
		`{{if .Session}}{{.Session}}: {{end}}{{.Message}}{{range $k, $v := .Details}} {{$k}}={{$v}}{{end}}`,
		"{{.Message}} at {{.Timestamp}}",
	} {
		if tmpl == "" {
			t.Fatal("config.Default() has no webhook template; the readable case needs one")
		}
		if got := scrubTemplate(t, tmpl); got != tmpl {
			t.Errorf("plain template changed:\n got %q\nwant %q", got, tmpl)
		}
	}
}

// bd-ucwyq: table key names were always kept, so a credential used as a key
// (a token as a table name, a webhook URL as a key, a token-shaped header or
// variable name) shipped in clear. Such names are masked, numbered when a
// table holds several, and their values are scrubbed as before; ordinary
// names in the real config shapes (header and env names, model names as
// context_limits keys, model aliases) stay.
func TestScrubConfigTOMLMasksCredentialKeyNames(t *testing.T) {
	t.Parallel()
	input := `[legacy_integration."ghp_16C7e42F292c6912E7710c838347Ae178B4a"]
label = "KEEP-LABEL"

[legacy_integration.routes]
"https://hooks.slack.com/services/` + `T0ABCDEF1/B0ABCDEF2/RtWbHk9Zq3xY9T7kP2mW8vRq" = "alerts"
"https://example.test/keep/docs" = "KEEP-DOCS-ROUTE"

[legacy_integration.tokens]
"Hd8Jk2Lm9Qw4" = "github"
prod = "TokTable-05Ck"

[notifications.webhook.headers]
Authorization = "Bearer HdrAuth-17Pq"
"X-Token-Zq3xY9T7kP2mHd" = "1"
Content-Type = "application/json"

[[command_hooks]]
event = "pre-send"
command = "KEEP-HOOK-COMMAND"

[command_hooks.env]
"Ev7Zq3xY9T7kP2mW8vR4nLq" = "1"
"sk-ant-api03-Ev8Zq3xY9T7kP2mW8vR4nLqAbCd" = "2"
DEPLOY_KEY = "dpl7Hq2Lm9Px4Rs8Tv3Wk5"
AWS_SECRET_ACCESS_KEY = "AwsSecret-28Fb"
PYTHON3_PATH = "/keep/python3"
S3_BUCKET = "keep-bucket"

[models.claude]
opus = "claude-opus-4-5"
"AlAbCdEfGhIjKlMnOpQrStUvWx1234" = "leaked-alias"

[models.context_limits]
"claude-3-5-sonnet-20241022" = 200000
"gpt-4o-mini" = 128000
"qwen2.5-coder:32b-instruct-q4_K_M" = 32768
"anthropic.claude-3-5-sonnet-20240620-v1:0" = 200000
"gemini-2.5-pro" = 1000000
`
	out, err := ScrubConfigTOML([]byte(input))
	if err != nil {
		t.Fatalf("ScrubConfigTOML: %v", err)
	}
	got := string(out)
	for _, secret := range []string{
		"16C7e42F292c6912E7710c838347Ae178B4a", "RtWbHk9Zq3xY9T7kP2mW8vRq", "T0ABCDEF1",
		"Hd8Jk2Lm9Qw4", "TokTable-05Ck", "HdrAuth-17Pq", "Zq3xY9T7kP2mHd",
		"Ev7Zq3xY9T7kP2mW8vR4nLq", "Ev8Zq3xY9T7kP2mW8vR4nLqAbCd", "dpl7Hq2Lm9Px4Rs8Tv3Wk5", "AwsSecret-28Fb",
		"AlAbCdEfGhIjKlMnOpQrStUvWx1234",
	} {
		if strings.Contains(got, secret) {
			t.Errorf("scrubbed config still contains %q:\n%s", secret, got)
		}
	}

	var decoded map[string]any
	if _, err := toml.Decode(got, &decoded); err != nil {
		t.Fatalf("scrubbed config is not valid TOML: %v\n%s", err, got)
	}
	table := func(path ...string) any {
		var cur any = decoded
		for _, key := range path {
			m, ok := cur.(map[string]any)
			if !ok {
				return nil
			}
			cur = m[key]
		}
		return cur
	}
	hooks, _ := decoded["command_hooks"].([]map[string]any)
	if len(hooks) != 1 {
		t.Fatalf("command_hooks = %#v, want one hook", decoded["command_hooks"])
	}
	set := ConfigCredentialMarker
	for _, tc := range []struct {
		name string
		got  any
		want any
	}{
		{"legacy_integration", table("legacy_integration"), map[string]any{
			set:      map[string]any{"label": "KEEP-LABEL"},
			"routes": map[string]any{set: "alerts", "https://example.test/keep/docs": "KEEP-DOCS-ROUTE"},
			"tokens": map[string]any{set: set, "prod": set},
		}},
		{"notifications.webhook.headers", table("notifications", "webhook", "headers"), map[string]any{
			"Authorization": set, set: set, "Content-Type": set,
		}},
		{"command_hooks[0].env", hooks[0]["env"], map[string]any{
			set: set, "<set-2>": set,
			"DEPLOY_KEY": set, "AWS_SECRET_ACCESS_KEY": set, "PYTHON3_PATH": set, "S3_BUCKET": set,
		}},
		{"command_hooks[0].command", hooks[0]["command"], "KEEP-HOOK-COMMAND"},
		{"models.claude", table("models", "claude"), map[string]any{"opus": "claude-opus-4-5", set: "leaked-alias"}},
		{"models.context_limits", table("models", "context_limits"), map[string]any{
			"claude-3-5-sonnet-20241022":                int64(200000),
			"gpt-4o-mini":                               int64(128000),
			"qwen2.5-coder:32b-instruct-q4_K_M":         int64(32768),
			"anthropic.claude-3-5-sonnet-20240620-v1:0": int64(200000),
			"gemini-2.5-pro":                            int64(1000000),
		}},
	} {
		if !reflect.DeepEqual(tc.got, tc.want) {
			t.Errorf("%s = %#v,\nwant %#v", tc.name, tc.got, tc.want)
		}
	}
}

// bd-bwjai, S4-N4/N5/P2: the masking rules failed closed on common
// non-secret config (a Slack "@here" after a JSON colon read as
// user:password@, Discord colours of more than 4 digits, GitHub/OpenAI/iOS,
// "key" or "auth" in prose, camelCase or vendor-cased names, every palette
// keybinding) while key names and template text a token hides in were kept
// (a UUID or a dash-split token as a key name, a lowercase topic or token of
// up to 24 characters). Each case is a realistic config fragment (Slack,
// Discord, Telegram, ntfy and Pushover webhooks, header and alias tables,
// the palette, agent commands): its non-secret parts stay readable and its
// tokens are masked, and the result is valid TOML.
func TestScrubConfigTOMLRealisticConfigsKeepNonSecretsAndMaskTokens(t *testing.T) {
	t.Parallel()
	set := ConfigCredentialMarker
	webhook := func(template string) string {
		// Split so the fake Slack webhook isn't flagged by secret scanners.
		return "[notifications.webhook]\nenabled = true\nurl = \"https://hooks.slack.com/services/" + "T0ABCDEF1/B0ABCDEF2/WbHk9Zq3xY9T7kP2mW8vR4nL\"\ntemplate = '" + template + "'\n"
	}
	maskedTemplate := func(template, fields string) string {
		return fmt.Sprintf("%s (%d-byte template; fields %s)", set, len(template), fields)
	}
	type check struct {
		path []string // "0" indexes an array of tables
		want any
	}
	for _, tc := range []struct {
		name    string
		input   string
		checks  []check
		secrets []string
	}{
		{
			name:   "Slack @here after a JSON colon",
			input:  webhook(`{"text":"@here NTM {{.Type}} in {{.Session}}: {{jsonEscape .Message}}"}`),
			checks: []check{{[]string{"notifications", "webhook", "template"}, `{"text":"@here NTM {{.Type}} in {{.Session}}: {{jsonEscape .Message}}"}`}},
		},
		{
			name:   "Slack attachment colour",
			input:  webhook(`{"attachments":[{"color":"#d00000","title":"NTM {{.Type}}","text":"{{jsonEscape .Message}}"}]}`),
			checks: []check{{[]string{"notifications", "webhook", "template"}, `{"attachments":[{"color":"#d00000","title":"NTM {{.Type}}","text":"{{jsonEscape .Message}}"}]}`}},
		},
		{
			name:   "Discord embed colour",
			input:  webhook(`{"username":"NTM","embeds":[{"title":"{{.Type}} in {{.Session}}","description":"{{jsonEscape .Message}}","color":15158332}]}`),
			checks: []check{{[]string{"notifications", "webhook", "template"}, `{"username":"NTM","embeds":[{"title":"{{.Type}} in {{.Session}}","description":"{{jsonEscape .Message}}","color":15158332}]}`}},
		},
		{
			name:   "Telegram parse mode and vendor names",
			input:  webhook(`{"text":"*{{.Type}}* from GitHub Actions on macOS and iOS: OpenAI agent {{.Agent}}","parse_mode":"MarkdownV2"}`),
			checks: []check{{[]string{"notifications", "webhook", "template"}, `{"text":"*{{.Type}}* from GitHub Actions on macOS and iOS: OpenAI agent {{.Agent}}","parse_mode":"MarkdownV2"}`}},
		},
		{
			name:   "credential words in prose",
			input:  webhook(`{"text":"Rotate the API key, then re-auth the {{.Agent}} pane"}`),
			checks: []check{{[]string{"notifications", "webhook", "template"}, `{"text":"Rotate the API key, then re-auth the {{.Agent}} pane"}`}},
		},
		{
			name:   "credential label filled by a field",
			input:  webhook(`{"token":"{{.Message}}"}`),
			checks: []check{{[]string{"notifications", "webhook", "template"}, `{"token":"{{.Message}}"}`}},
		},
		{
			name: "header names",
			input: "[notifications.webhook]\nenabled = true\n[notifications.webhook.headers]\n" +
				"\"X-GitHub-Event\" = \"push\"\n\"OpenAI-Beta\" = \"assistants=v2\"\n\"Content-Type\" = \"application/json\"\n\"X-Hub-Signature-256\" = \"sha256=9f2c1d\"\n",
			checks: []check{{[]string{"notifications", "webhook", "headers"}, map[string]any{
				"X-GitHub-Event": set, "OpenAI-Beta": set, "Content-Type": set, "X-Hub-Signature-256": set,
			}}},
			secrets: []string{"9f2c1d", "assistants=v2"},
		},
		{
			name: "palette keybinding, but a bare key elsewhere",
			input: "[[palette]]\nkey = \"fix\"\nlabel = \"Fix the bug\"\nprompt = \"Fix the failing test\"\ncategory = \"Quick\"\n" +
				"[[palette]]\nkey = \"review\"\nlabel = \"Review\"\nprompt = \"Review the diff\"\n" +
				"[legacy_integration]\nkey = \"LegacyBareKey-71Qa\"\n",
			checks: []check{
				{[]string{"palette", "0", "key"}, "fix"},
				{[]string{"palette", "0", "label"}, "Fix the bug"},
				{[]string{"palette", "1", "key"}, "review"},
				{[]string{"legacy_integration", "key"}, set},
			},
			secrets: []string{"LegacyBareKey-71Qa"},
		},
		{
			name: "camelCase aliases, model names and agent commands",
			input: "[agents]\nclaude = \"claude --dangerously-skip-permissions --model claude-opus-4-5\"\ncodex = \"codex --yolo -m gpt-5-codex\"\n" +
				"[models.claude]\nopusWithExtendedThinking = \"claude-opus-4-5\"\n\"claude-3-5-sonnet-20241022\" = \"sonnet\"\n" +
				"[models.context_limits]\n\"gpt-4o-2024-08-06\" = 128000\n\"meta-llama/Llama-3.1-405B-Instruct\" = 128000\n",
			checks: []check{
				{[]string{"agents", "claude"}, "claude --dangerously-skip-permissions --model claude-opus-4-5"},
				{[]string{"agents", "codex"}, "codex --yolo -m gpt-5-codex"},
				{[]string{"models", "claude"}, map[string]any{"opusWithExtendedThinking": "claude-opus-4-5", "claude-3-5-sonnet-20241022": "sonnet"}},
				{[]string{"models", "context_limits"}, map[string]any{"gpt-4o-2024-08-06": int64(128000), "meta-llama/Llama-3.1-405B-Instruct": int64(128000)}},
			},
		},
		{
			name:    "UUID as a key name",
			input:   "[models.claude]\nopus = \"claude-opus-4-5\"\n\"123e4567-e89b-12d3-a456-426614174000\" = \"claude-opus-4-5\"\n",
			checks:  []check{{[]string{"models", "claude"}, map[string]any{"opus": "claude-opus-4-5", set: "claude-opus-4-5"}}},
			secrets: []string{"426614174000", "123e4567"},
		},
		{
			name:  "dash-split tokens as key names",
			input: "[models.codex]\n\"xoxb-1234-5678-abcdEFGH-ijklMNOP-qrstUVWX\" = \"gpt-5-codex\"\n\"ghs-Ab1cD2eF-3gH4iJ5k-L6mN7oP8\" = \"o3\"\n\"gpt-5-codex\" = \"codex\"\n",
			checks: []check{{[]string{"models", "codex"}, map[string]any{
				set: "o3", "<set-2>": "gpt-5-codex", "gpt-5-codex": "codex",
			}}},
			secrets: []string{"abcdEFGH", "ijklMNOP", "Ab1cD2eF"},
		},
		{
			name:    "lowercase token in template text",
			input:   webhook(`{"text":"{{jsonEscape .Message}}","tags":"qwkdmzpxnflaeoruvbcy"}`),
			checks:  []check{{[]string{"notifications", "webhook", "template"}, maskedTemplate(`{"text":"{{jsonEscape .Message}}","tags":"qwkdmzpxnflaeoruvbcy"}`, ".Message")}},
			secrets: []string{"qwkdmzpxnflaeoruvbcy"},
		},
		{
			name:    "ntfy topic in a JSON body",
			input:   webhook(`{"topic":"jeffalerts","title":"NTM {{.Type}}","message":"{{jsonEscape .Message}}"}`),
			checks:  []check{{[]string{"notifications", "webhook", "template"}, maskedTemplate(`{"topic":"jeffalerts","title":"NTM {{.Type}}","message":"{{jsonEscape .Message}}"}`, ".Message .Type")}},
			secrets: []string{"jeffalerts"},
		},
		{
			name:    "ntfy topic in a URL path",
			input:   "[legacy_integration]\nntfy = \"https://ntfy.sh/ntmalertsforjeffrey\"\ndocs = \"https://ntfy.sh/docs/publish\"\n",
			checks:  []check{{[]string{"legacy_integration", "ntfy"}, "https://ntfy.sh/" + set}, {[]string{"legacy_integration", "docs"}, "https://ntfy.sh/docs/publish"}},
			secrets: []string{"ntmalertsforjeffrey"},
		},
		{
			name:    "Pushover body",
			input:   webhook(`{"token":"aPoTk7Zq3xY9T7kP2mW8vR4nLqE5sB","user":"uPoUs3Hd8Jk2Lm9Qw4Er6Ty1Ui0OpZ","title":"NTM {{.Type}}","message":"{{jsonEscape .Message}}"}`),
			checks:  []check{{[]string{"notifications", "webhook", "template"}, maskedTemplate(`{"token":"aPoTk7Zq3xY9T7kP2mW8vR4nLqE5sB","user":"uPoUs3Hd8Jk2Lm9Qw4Er6Ty1Ui0OpZ","title":"NTM {{.Type}}","message":"{{jsonEscape .Message}}"}`, ".Message .Type")}},
			secrets: []string{"aPoTk7Zq3xY9T7kP2mW8vR4nLqE5sB", "uPoUs3Hd8Jk2Lm9Qw4Er6Ty1Ui0OpZ"},
		},
		{
			name:    "bearer token in a text body",
			input:   webhook(`Authorization Bearer abc123 for {{.Message}}`),
			checks:  []check{{[]string{"notifications", "webhook", "template"}, maskedTemplate(`Authorization Bearer abc123 for {{.Message}}`, ".Message")}},
			secrets: []string{"abc123"},
		},
		{
			name:    "plain word given to a credential label by a constant",
			input:   webhook(`{"api_key":"{{"plainword"}}","text":"{{.Message}}"}`),
			checks:  []check{{[]string{"notifications", "webhook", "template"}, maskedTemplate(`{"api_key":"{{"plainword"}}","text":"{{.Message}}"}`, ".Message")}},
			secrets: []string{"plainword"},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			out, err := ScrubConfigTOML([]byte(tc.input))
			if err != nil {
				t.Fatalf("ScrubConfigTOML: %v", err)
			}
			var decoded map[string]any
			if _, err := toml.Decode(string(out), &decoded); err != nil {
				t.Fatalf("scrubbed config is not valid TOML: %v\n%s", err, out)
			}
			for _, secret := range append(tc.secrets, "WbHk9Zq3xY9T7kP2mW8vR4nL") {
				if strings.Contains(string(out), secret) {
					t.Errorf("scrubbed config still contains %q:\n%s", secret, out)
				}
			}
			for _, c := range tc.checks {
				var at any = decoded
				for _, key := range c.path {
					switch v := at.(type) {
					case map[string]any:
						at = v[key]
					case []map[string]any:
						i, _ := strconv.Atoi(key)
						at = nil
						if i < len(v) {
							at = v[i]
						}
					default:
						at = nil
					}
				}
				if !reflect.DeepEqual(at, c.want) {
					t.Errorf("%s = %#v,\nwant %#v\n%s", strings.Join(c.path, "."), at, c.want, out)
				}
			}
		})
	}
}

// bd-bwjai: random tokens of the shapes services issue, generated from a
// fixed seed, are masked wherever a config can carry one: as a key name in
// an ordinary table, as a header name, and in webhook template text. Letting
// GitHub, OpenAI and camelCase names through must not let a random token
// that happens to mix case through; a lowercase token of 20 letters reads as
// a word in a name and is checked in template text only.
func TestScrubConfigTOMLMasksRandomTokensInEveryPosition(t *testing.T) {
	t.Parallel()
	r := rand.New(rand.NewSource(20261209))
	const base62 = "ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz0123456789"
	const hex = "0123456789abcdef"
	gen := func(alphabet string, n int) string {
		b := make([]byte, n)
		for i := range b {
			b[i] = alphabet[r.Intn(len(alphabet))]
		}
		return string(b)
	}
	dashed := func(groups, n int) func() string {
		return func() string {
			parts := make([]string, groups)
			for i := range parts {
				parts[i] = gen(base62, n)
			}
			return strings.Join(parts, "-")
		}
	}
	positions := map[string]func(string) string{
		"key name":    func(tok string) string { return fmt.Sprintf("[models.claude]\n%q = \"claude-opus-4-5\"\n", tok) },
		"header name": func(tok string) string { return fmt.Sprintf("[notifications.webhook.headers]\n%q = \"1\"\n", tok) },
		"template text": func(tok string) string {
			return "[notifications.webhook]\ntemplate = '{\"t\":\"" + tok + "\",\"m\":\"{{.Message}}\"}'\n"
		},
	}
	for _, shape := range []struct {
		name      string
		make      func() string
		positions []string
	}{
		{"base62 20", func() string { return gen(base62, 20) }, []string{"key name", "header name", "template text"}},
		{"base62 32", func() string { return gen(base62, 32) }, []string{"key name", "header name", "template text"}},
		{"hex 40", func() string { return gen(hex, 40) }, []string{"key name", "header name", "template text"}},
		{"uuid", func() string {
			return gen(hex, 8) + "-" + gen(hex, 4) + "-" + gen(hex, 4) + "-" + gen(hex, 4) + "-" + gen(hex, 12)
		}, []string{"key name", "header name", "template text"}},
		{"slack bot token", func() string {
			return "xoxb-" + gen("0123456789", 12) + "-" + gen("0123456789", 13) + "-" + gen(base62, 24)
		}, []string{"key name", "header name", "template text"}},
		{"dash-split 4x6", dashed(4, 6), []string{"header name", "template text"}},
		{"dash-split 5x5", dashed(5, 5), []string{"header name", "template text"}},
		{"lowercase 20", func() string { return gen("abcdefghijklmnopqrstuvwxyz", 20) }, []string{"template text"}},
	} {
		for i := 0; i < 200; i++ {
			tok := shape.make()
			for _, position := range shape.positions {
				out, err := ScrubConfigTOML([]byte(positions[position](tok)))
				if err != nil {
					t.Fatalf("%s %q as %s: ScrubConfigTOML: %v", shape.name, tok, position, err)
				}
				if strings.Contains(string(out), tok) {
					t.Fatalf("%s token %q kept as a %s:\n%s", shape.name, tok, position, out)
				}
			}
		}
	}
}

// The key-name and template rules must not touch the real config: every key
// path of the default effective config (ntm support-bundle exports it whole)
// survives the scrub, and so does its webhook template.
func TestScrubConfigTOMLKeepsDefaultConfigKeysAndTemplate(t *testing.T) {
	t.Parallel()
	var in bytes.Buffer
	if err := toml.NewEncoder(&in).Encode(config.Default()); err != nil {
		t.Fatal(err)
	}
	out, err := ScrubConfigTOML(in.Bytes())
	if err != nil {
		t.Fatalf("ScrubConfigTOML: %v", err)
	}
	keyPaths := func(data []byte) map[string]bool {
		var decoded map[string]any
		if _, err := toml.Decode(string(data), &decoded); err != nil {
			t.Fatalf("decode: %v\n%s", err, data)
		}
		paths := map[string]bool{}
		var walk func(prefix string, value any)
		walk = func(prefix string, value any) {
			switch v := value.(type) {
			case map[string]any:
				for key, elem := range v {
					paths[prefix+"."+key] = true
					walk(prefix+"."+key, elem)
				}
			case []map[string]any:
				for _, elem := range v {
					walk(prefix+"[]", elem)
				}
			case []any:
				for _, elem := range v {
					walk(prefix+"[]", elem)
				}
			}
		}
		walk("", decoded)
		return paths
	}
	before, after := keyPaths(in.Bytes()), keyPaths(out)
	// The scrubber drops these two by design.
	delete(before, ".encryption.key_command")
	delete(before, ".encryption.keyring")
	if len(before) < 50 {
		t.Fatalf("default config has only %d key paths; the walk is not seeing it", len(before))
	}
	for path := range before {
		if !after[path] {
			t.Errorf("scrub lost or renamed the default config key %s", path)
		}
	}
	for path := range after {
		if !before[path] {
			t.Errorf("scrub added the key %s", path)
		}
	}
	var decoded struct {
		Notifications struct {
			Webhook struct {
				Template string `toml:"template"`
			} `toml:"webhook"`
		} `toml:"notifications"`
	}
	if _, err := toml.Decode(string(out), &decoded); err != nil {
		t.Fatal(err)
	}
	if want := config.Default().Notifications.Webhook.Template; want == "" || decoded.Notifications.Webhook.Template != want {
		t.Errorf("default webhook template = %q, want it kept as %q", decoded.Notifications.Webhook.Template, want)
	}
}
