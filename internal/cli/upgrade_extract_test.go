package cli

import (
	"archive/tar"
	"archive/zip"
	"bytes"
	"compress/gzip"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// bd-i7w7q: extractTarGz / extractZip used unbounded io.Copy. A
// malicious or corrupted release artifact could contain a small
// compressed entry that expands to gigabytes. The fix uses io.CopyN
// with maxArchiveEntryBytes+1 so the function can detect overflow.
// Tests override maxArchiveEntryBytes with a small ceiling to drive
// the detection path without authoring gigabyte fixtures.

func writeTarGzWithEntry(t *testing.T, name string, body []byte, mode int64) string {
	t.Helper()
	dir := t.TempDir()
	archivePath := filepath.Join(dir, "test.tar.gz")
	f, err := os.Create(archivePath)
	if err != nil {
		t.Fatalf("create archive: %v", err)
	}
	defer f.Close()
	gzw := gzip.NewWriter(f)
	tw := tar.NewWriter(gzw)
	hdr := &tar.Header{
		Name:     name,
		Mode:     mode,
		Size:     int64(len(body)),
		Typeflag: tar.TypeReg,
	}
	if err := tw.WriteHeader(hdr); err != nil {
		t.Fatalf("write header: %v", err)
	}
	if _, err := tw.Write(body); err != nil {
		t.Fatalf("write body: %v", err)
	}
	if err := tw.Close(); err != nil {
		t.Fatalf("close tar: %v", err)
	}
	if err := gzw.Close(); err != nil {
		t.Fatalf("close gzip: %v", err)
	}
	return archivePath
}

func TestExtractTarGz_NormalEntryUnderCapSucceeds(t *testing.T) {
	prev := maxArchiveEntryBytes
	maxArchiveEntryBytes = 1024 // 1 KB ceiling
	t.Cleanup(func() { maxArchiveEntryBytes = prev })

	archive := writeTarGzWithEntry(t, "ntm", bytes.Repeat([]byte("a"), 100), 0o755)
	dest := t.TempDir()

	binaryPath, err := extractTarGz(archive, dest)
	if err != nil {
		t.Fatalf("extractTarGz failed: %v", err)
	}
	if filepath.Base(binaryPath) != "ntm" {
		t.Errorf("binary path = %q, want path ending in ntm", binaryPath)
	}
	data, err := os.ReadFile(binaryPath)
	if err != nil {
		t.Fatalf("read extracted binary: %v", err)
	}
	if len(data) != 100 {
		t.Errorf("extracted size = %d, want 100", len(data))
	}
}

func TestExtractTarGz_NestedEntryWithoutDirectoryHeaderSucceeds(t *testing.T) {
	archive := writeTarGzWithEntry(t, "release/ntm", []byte("hello"), 0o755)
	dest := t.TempDir()

	binaryPath, err := extractTarGz(archive, dest)
	if err != nil {
		t.Fatalf("extractTarGz failed: %v", err)
	}
	if filepath.Base(binaryPath) != "ntm" {
		t.Errorf("binary path = %q, want path ending in ntm", binaryPath)
	}
	if _, err := os.Stat(binaryPath); err != nil {
		t.Fatalf("stat extracted nested binary: %v", err)
	}
}

func TestExtractTarGz_RejectsTraversalEntry(t *testing.T) {
	archive := writeTarGzWithEntry(t, "../ntm", []byte("hello"), 0o755)
	dest := t.TempDir()

	_, err := extractTarGz(archive, dest)
	if err == nil {
		t.Fatal("extractTarGz returned nil error for traversal entry")
	}
	if !strings.Contains(err.Error(), "illegal archive entry path") {
		t.Fatalf("error = %q, want illegal archive entry path", err.Error())
	}
}

func TestExtractTarGz_EntryExceedsCapErrorsWithBombMessage(t *testing.T) {
	prev := maxArchiveEntryBytes
	maxArchiveEntryBytes = 1024 // 1 KB ceiling
	t.Cleanup(func() { maxArchiveEntryBytes = prev })

	// Body 2 KB > 1 KB cap.
	archive := writeTarGzWithEntry(t, "ntm", bytes.Repeat([]byte("b"), 2048), 0o755)
	dest := t.TempDir()

	_, err := extractTarGz(archive, dest)
	if err == nil {
		t.Fatalf("extractTarGz returned nil error for oversized entry, want bomb-detection error")
	}
	if !strings.Contains(err.Error(), "decompression bomb") {
		t.Errorf("error = %q, want it to mention decompression bomb", err.Error())
	}
}

func writeZipWithEntry(t *testing.T, name string, body []byte) string {
	t.Helper()
	dir := t.TempDir()
	archivePath := filepath.Join(dir, "test.zip")
	f, err := os.Create(archivePath)
	if err != nil {
		t.Fatalf("create archive: %v", err)
	}
	defer f.Close()
	zw := zip.NewWriter(f)
	w, err := zw.Create(name)
	if err != nil {
		t.Fatalf("zip create entry: %v", err)
	}
	if _, err := w.Write(body); err != nil {
		t.Fatalf("zip write body: %v", err)
	}
	if err := zw.Close(); err != nil {
		t.Fatalf("close zip: %v", err)
	}
	return archivePath
}

func TestExtractZip_NormalEntryUnderCapSucceeds(t *testing.T) {
	prev := maxArchiveEntryBytes
	maxArchiveEntryBytes = 1024
	t.Cleanup(func() { maxArchiveEntryBytes = prev })

	archive := writeZipWithEntry(t, "ntm", bytes.Repeat([]byte("a"), 100))
	dest := t.TempDir()

	binaryPath, err := extractZip(archive, dest)
	if err != nil {
		t.Fatalf("extractZip failed: %v", err)
	}
	if filepath.Base(binaryPath) != "ntm" {
		t.Errorf("binary path = %q, want path ending in ntm", binaryPath)
	}
}

func TestExtractZip_EntryExceedsCapErrorsWithBombMessage(t *testing.T) {
	prev := maxArchiveEntryBytes
	maxArchiveEntryBytes = 1024
	t.Cleanup(func() { maxArchiveEntryBytes = prev })

	archive := writeZipWithEntry(t, "ntm", bytes.Repeat([]byte("b"), 2048))
	dest := t.TempDir()

	_, err := extractZip(archive, dest)
	if err == nil {
		t.Fatalf("extractZip returned nil error for oversized entry, want bomb-detection error")
	}
	if !strings.Contains(err.Error(), "decompression bomb") {
		t.Errorf("error = %q, want it to mention decompression bomb", err.Error())
	}
}

func TestExtractZip_RejectsTraversalEntry(t *testing.T) {
	archive := writeZipWithEntry(t, "../ntm", []byte("hello"))
	dest := t.TempDir()

	_, err := extractZip(archive, dest)
	if err == nil {
		t.Fatal("extractZip returned nil error for traversal entry")
	}
	if !strings.Contains(err.Error(), "illegal archive entry path") {
		t.Fatalf("error = %q, want illegal archive entry path", err.Error())
	}
}

// bd-o7fx1: zip entries can carry setuid/setgid/sticky via external_attr,
// which f.Mode() translates to os.FileMode with the Go-level Mode* bits
// set. Without masking, os.OpenFile honors them and rename(2) carries
// the setuid bit into root-owned /usr/local/bin/ntm during a sudo
// upgrade. The tar path is currently safe by accident — os.FileMode(int)
// is a uint32 cast that does not set the Go-level bits — but it is
// hardened defensively against a future refactor to header.FileInfo().Mode().

func writeZipWithEntryAndMode(t *testing.T, name string, body []byte, mode os.FileMode) string {
	t.Helper()
	dir := t.TempDir()
	archivePath := filepath.Join(dir, "test.zip")
	f, err := os.Create(archivePath)
	if err != nil {
		t.Fatalf("create archive: %v", err)
	}
	defer f.Close()
	zw := zip.NewWriter(f)
	hdr := &zip.FileHeader{Name: name, Method: zip.Deflate}
	hdr.SetMode(mode)
	w, err := zw.CreateHeader(hdr)
	if err != nil {
		t.Fatalf("zip create header: %v", err)
	}
	if _, err := w.Write(body); err != nil {
		t.Fatalf("zip write body: %v", err)
	}
	if err := zw.Close(); err != nil {
		t.Fatalf("close zip: %v", err)
	}
	return archivePath
}

// Pin that perm bits 0o755 survive the mask — extraction must still
// produce an executable file. (The tar path is safe-by-accident today;
// this guards the perm-preservation contract for the defensive mask.)
func TestExtractTarGz_PreservesLowerPermBitsThroughMask(t *testing.T) {
	archive := writeTarGzWithEntry(t, "ntm", []byte("hello"), 0o6755)
	dest := t.TempDir()

	binaryPath, err := extractTarGz(archive, dest)
	if err != nil {
		t.Fatalf("extractTarGz failed: %v", err)
	}
	info, err := os.Stat(binaryPath)
	if err != nil {
		t.Fatalf("stat extracted binary: %v", err)
	}
	if info.Mode().Perm() != 0o755 {
		t.Errorf("extracted file perm = %v, want 0o755 (lower 9 bits preserved)", info.Mode().Perm())
	}
}

func TestExtractZip_StripsSetuidSetgidStickyBits(t *testing.T) {
	archive := writeZipWithEntryAndMode(t, "ntm", []byte("hello"), os.FileMode(0o4755)|os.ModeSetuid|os.ModeSetgid|os.ModeSticky)
	dest := t.TempDir()

	binaryPath, err := extractZip(archive, dest)
	if err != nil {
		t.Fatalf("extractZip failed: %v", err)
	}
	info, err := os.Stat(binaryPath)
	if err != nil {
		t.Fatalf("stat extracted binary: %v", err)
	}
	mode := info.Mode()
	if mode&os.ModeSetuid != 0 {
		t.Errorf("extracted file kept setuid bit (mode = %v), want stripped", mode)
	}
	if mode&os.ModeSetgid != 0 {
		t.Errorf("extracted file kept setgid bit (mode = %v), want stripped", mode)
	}
	if mode&os.ModeSticky != 0 {
		t.Errorf("extracted file kept sticky bit (mode = %v), want stripped", mode)
	}
}

func TestUpgradeVersionMatches(t *testing.T) {
	tests := []struct {
		name     string
		actual   string
		expected string
		want     bool
	}{
		{name: "accepts v prefix", actual: "v1.4.1", expected: "1.4.1", want: true},
		{name: "accepts normalized prerelease", actual: "1.4.1-rc1", expected: "1.4.1", want: true},
		{name: "rejects prefix collision", actual: "1.4.10", expected: "1.4.1", want: false},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := upgradeVersionMatches(tt.actual, tt.expected); got != tt.want {
				t.Errorf("upgradeVersionMatches(%q, %q) = %v, want %v", tt.actual, tt.expected, got, tt.want)
			}
		})
	}
}

func TestRunUpgradeCheckJSONEmitsStructuredAssetMismatchJSON(t *testing.T) {
	originalFetch := fetchReleaseForUpgrade
	originalVersion := Version
	t.Cleanup(func() {
		fetchReleaseForUpgrade = originalFetch
		Version = originalVersion
	})
	Version = "1.0.0"

	fetchReleaseForUpgrade = func(string) (*GitHubRelease, error) {
		return &GitHubRelease{
			TagName: "v1.2.3",
			HTMLURL: "https://example.invalid/releases/v1.2.3",
			Assets: []GitHubAsset{
				{Name: "ntm_1.2.3_plan9_mips.tar.gz", Size: 1024},
			},
		}, nil
	}

	var stdout bytes.Buffer
	err := runUpgradeCheckJSON(&stdout, true, false, "v1.2.3")
	var assetErr *upgradeError
	if !errors.As(err, &assetErr) {
		t.Fatalf("runUpgradeCheckJSON error = %v, want *upgradeError", err)
	}

	payload := bytes.TrimSpace(stdout.Bytes())
	if !json.Valid(payload) {
		t.Fatalf("runUpgradeCheckJSON stdout is not valid JSON: %q", payload)
	}
	var parsed upgradeError
	if err := json.Unmarshal(payload, &parsed); err != nil {
		t.Fatalf("unmarshal upgradeError JSON: %v", err)
	}
	if parsed.ReleaseURL != "https://example.invalid/releases/v1.2.3" || len(parsed.TriedNames) == 0 {
		t.Fatalf("unexpected upgradeError JSON payload: %+v", parsed)
	}
}

func TestExtractArchives_TotalSizeAndEntryCaps(t *testing.T) {
	origEntries := maxArchiveEntries
	origTotal := maxArchiveTotalBytes
	t.Cleanup(func() {
		maxArchiveEntries = origEntries
		maxArchiveTotalBytes = origTotal
	})

	// Build a tar.gz with 3 small files totaling 15 bytes.
	tarPath := filepath.Join(t.TempDir(), "multi.tar.gz")
	tf, err := os.Create(tarPath)
	if err != nil {
		t.Fatal(err)
	}
	gw := gzip.NewWriter(tf)
	tw := tar.NewWriter(gw)
	for _, name := range []string{"a.txt", "b.txt", "ntm"} {
		body := []byte("12345")
		if err := tw.WriteHeader(&tar.Header{Name: name, Mode: 0o755, Size: int64(len(body))}); err != nil {
			t.Fatal(err)
		}
		if _, err := tw.Write(body); err != nil {
			t.Fatal(err)
		}
	}
	_ = tw.Close()
	_ = gw.Close()
	_ = tf.Close()

	maxArchiveEntries = 2
	maxArchiveTotalBytes = 1024
	if _, err := extractTarGz(tarPath, t.TempDir()); err == nil || !strings.Contains(err.Error(), "max entries") {
		t.Fatalf("extractTarGz entry cap = %v, want max entries error", err)
	}

	maxArchiveEntries = 10
	maxArchiveTotalBytes = 10
	if _, err := extractTarGz(tarPath, t.TempDir()); err == nil || !strings.Contains(err.Error(), "max total decompressed size") {
		t.Fatalf("extractTarGz total size cap = %v, want max total error", err)
	}
}

func TestReplaceBinary_IgnoresPreplantedNewSymlink(t *testing.T) {
	dir := t.TempDir()
	outside := filepath.Join(t.TempDir(), "victim")
	if err := os.WriteFile(outside, []byte("untouched"), 0o600); err != nil {
		t.Fatal(err)
	}
	current := filepath.Join(dir, "ntm")
	if err := os.WriteFile(current, []byte("old-bin"), 0o755); err != nil {
		t.Fatal(err)
	}
	newBin := filepath.Join(dir, "candidate")
	if err := os.WriteFile(newBin, []byte("new-bin"), 0o755); err != nil {
		t.Fatal(err)
	}
	// Pre-plant a symlink at the old predictable ".new" path.
	if err := os.Symlink(outside, current+".new"); err != nil {
		t.Skipf("symlink unsupported: %v", err)
	}
	if err := replaceBinary(newBin, current); err != nil {
		t.Fatalf("replaceBinary failed: %v", err)
	}
	victim, err := os.ReadFile(outside)
	if err != nil {
		t.Fatal(err)
	}
	if string(victim) != "untouched" {
		t.Fatalf("replaceBinary followed pre-planted .new symlink! victim=%q", string(victim))
	}
	got, err := os.ReadFile(current)
	if err != nil || string(got) != "new-bin" {
		t.Fatalf("installed binary = (%q, %v), want new-bin", string(got), err)
	}
}

func TestWriteSafeExtractFile_BlocksSymlinksAndAllowsDotDotPrefix(t *testing.T) {
	t.Parallel()
	base := t.TempDir()
	outside := t.TempDir()
	outsideFile := filepath.Join(outside, "victim.txt")
	if err := os.WriteFile(outsideFile, []byte("keep"), 0o600); err != nil {
		t.Fatal(err)
	}

	// Legitimate filename starting with ".." (not parent traversal) must succeed.
	if _, err := writeSafeExtractFile(base, "..env", []byte("OK=1\n")); err != nil {
		t.Fatalf("writeSafeExtractFile(..env) failed: %v", err)
	}
	if got, err := os.ReadFile(filepath.Join(base, "..env")); err != nil || string(got) != "OK=1\n" {
		t.Fatalf("..env content = (%q, %v)", string(got), err)
	}

	// Traversal and absolute paths must be blocked.
	for _, bad := range []string{"../escape.txt", "/tmp/abs.txt", ".."} {
		if _, err := writeSafeExtractFile(base, bad, []byte("nope")); err == nil {
			t.Fatalf("writeSafeExtractFile(%q) succeeded, want error", bad)
		}
	}

	// Symlink parent dir and symlink target file must be blocked.
	if err := os.Symlink(outside, filepath.Join(base, "linkdir")); err == nil {
		if _, err := writeSafeExtractFile(base, "linkdir/pwn.txt", []byte("bad")); err == nil {
			t.Fatal("writeSafeExtractFile traversed symlinked directory")
		}
		if _, statErr := os.Stat(filepath.Join(outside, "pwn.txt")); !os.IsNotExist(statErr) {
			t.Fatalf("symlink dir write created outside file: %v", statErr)
		}
	}
	if err := os.Symlink(outsideFile, filepath.Join(base, "linkfile.txt")); err == nil {
		if _, err := writeSafeExtractFile(base, "linkfile.txt", []byte("bad")); err == nil {
			t.Fatal("writeSafeExtractFile overwrote symlinked target file")
		}
		if got, _ := os.ReadFile(outsideFile); string(got) != "keep" {
			t.Fatalf("symlink file write modified outside victim: %q", string(got))
		}
	}
}

func TestExtractArchives_AllowsRootDotDirectoryEntry(t *testing.T) {
	t.Parallel()

	// Build tar.gz starting with "./" TypeDir header (common `tar -czf out.tar.gz .` output).
	tarPath := filepath.Join(t.TempDir(), "dotroot.tar.gz")
	tf, err := os.Create(tarPath)
	if err != nil {
		t.Fatal(err)
	}
	gw := gzip.NewWriter(tf)
	tw := tar.NewWriter(gw)
	if err := tw.WriteHeader(&tar.Header{Name: "./", Mode: 0o755, Typeflag: tar.TypeDir}); err != nil {
		t.Fatal(err)
	}
	body := []byte("ntm-bin")
	if err := tw.WriteHeader(&tar.Header{Name: "./ntm", Mode: 0o755, Size: int64(len(body)), Typeflag: tar.TypeReg}); err != nil {
		t.Fatal(err)
	}
	if _, err := tw.Write(body); err != nil {
		t.Fatal(err)
	}
	_ = tw.Close()
	_ = gw.Close()
	_ = tf.Close()

	gotBin, err := extractTarGz(tarPath, t.TempDir())
	if err != nil {
		t.Fatalf("extractTarGz with ./ root dir failed: %v", err)
	}
	if filepath.Base(gotBin) != "ntm" {
		t.Fatalf("extracted binary = %q, want ntm", gotBin)
	}

	// Build zip with "./" directory header.
	zipPath := filepath.Join(t.TempDir(), "dotroot.zip")
	zf, err := os.Create(zipPath)
	if err != nil {
		t.Fatal(err)
	}
	zw := zip.NewWriter(zf)
	if _, err := zw.Create("./"); err != nil {
		t.Fatal(err)
	}
	w, err := zw.Create("./ntm")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := w.Write(body); err != nil {
		t.Fatal(err)
	}
	_ = zw.Close()
	_ = zf.Close()

	gotZipBin, err := extractZip(zipPath, t.TempDir())
	if err != nil {
		t.Fatalf("extractZip with ./ root dir failed: %v", err)
	}
	if filepath.Base(gotZipBin) != "ntm" {
		t.Fatalf("extracted zip binary = %q, want ntm", gotZipBin)
	}
}

func TestUpgradeDownload_RejectsInsecureHTTPAndUntrustedHosts(t *testing.T) {
	t.Parallel()
	dest := filepath.Join(t.TempDir(), "asset")
	if err := downloadFile(dest, "http://github.com/Dicklesworthstone/ntm/releases/download/v1.0.0/ntm", 10); err == nil {
		t.Fatal("downloadFile accepted plaintext http:// URL")
	}
	if err := downloadFile(dest, "https://evil.example.com/ntm", 10); err == nil {
		t.Fatal("downloadFile accepted untrusted host")
	}
	if _, err := fetchChecksums(&GitHubRelease{
		Assets: []GitHubAsset{{Name: "SHA256SUMS", BrowserDownloadURL: "http://github.com/x/SHA256SUMS"}},
	}); err == nil {
		t.Fatal("fetchChecksums accepted plaintext http:// URL")
	}
}
