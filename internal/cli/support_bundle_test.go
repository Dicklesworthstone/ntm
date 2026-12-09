package cli

import (
	"archive/zip"
	"bytes"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/BurntSushi/toml"
	"github.com/spf13/cobra"

	"github.com/Dicklesworthstone/ntm/internal/bundle"
	"github.com/Dicklesworthstone/ntm/internal/checkpoint"
	"github.com/Dicklesworthstone/ntm/internal/config"
	"github.com/Dicklesworthstone/ntm/internal/encryption"
	"github.com/Dicklesworthstone/ntm/internal/events"
	"github.com/Dicklesworthstone/ntm/internal/history"
	"github.com/Dicklesworthstone/ntm/internal/startup"
)

func isolateSupportBundleToolPATH(t *testing.T) {
	t.Helper()
	toolDir := t.TempDir()
	writeFakeVersionTool(t, toolDir, "tmux", "tmux 3.4")
	t.Setenv("PATH", toolDir)
	t.Setenv("NTM_TMUX_BINARY", filepath.Join(toolDir, "tmux"))
	t.Setenv("AGENT_MAIL_URL", "http://127.0.0.1:1/mcp/")
}

func TestSupportBundleEncryptionCommandRoundTrip(t *testing.T) {
	isolateSupportBundleToolPATH(t)
	dir := t.TempDir()
	t.Setenv("HOME", dir)
	key := bytes.Repeat([]byte{0x43}, encryption.KeySize)
	t.Setenv("NTM_SUPPORT_BUNDLE_KEY", hex.EncodeToString(key))
	origCfg := cfg
	cfg = config.Default()
	cfg.Encryption.KeyEnv = "NTM_SUPPORT_BUNDLE_KEY"
	t.Cleanup(func() { cfg = origCfg })

	output := filepath.Join(dir, "diagnostics.zip")
	cmd := newSupportBundleCmd()
	cmd.SetArgs([]string{"--encrypt", "--include-events=false", "--output", output})
	if err := cmd.ExecuteContext(t.Context()); err != nil {
		t.Fatal(err)
	}
	encryptedPath := output + ".enc"
	data, err := os.ReadFile(encryptedPath)
	if err != nil || !encryption.IsEncryptedArtifact(data) {
		t.Fatalf("encrypted output missing: %v", err)
	}
	if _, err := os.Stat(output); !os.IsNotExist(err) {
		t.Fatalf("plaintext output was left behind: %v", err)
	}
	cmd = newSupportBundleCmd()
	cmd.SetArgs([]string{"--verify", encryptedPath})
	if err := cmd.ExecuteContext(t.Context()); err != nil {
		t.Fatalf("verify encrypted CLI output: %v", err)
	}
	cmd = newSupportBundleCmd()
	cmd.SetArgs([]string{"--decrypt", encryptedPath, "--output", output})
	if err := cmd.ExecuteContext(t.Context()); err != nil {
		t.Fatalf("decrypt CLI output: %v", err)
	}
	verified, err := bundle.Verify(output)
	if err != nil || !verified.Valid || verified.Encrypted {
		t.Fatalf("decrypted output: result=%+v error=%v", verified, err)
	}
	if verified.Manifest.FileCount() < 3 {
		t.Fatalf("diagnostic files missing: %+v", verified.Manifest)
	}
}

func TestSupportBundleEncryptionMissingKeyAndExplicitPlaintext(t *testing.T) {
	isolateSupportBundleToolPATH(t)
	dir := t.TempDir()
	t.Setenv("HOME", dir)
	t.Setenv("NTM_SUPPORT_BUNDLE_MISSING_KEY", "")
	origCfg := cfg
	cfg = config.Default()
	cfg.Encryption.Enabled = true
	cfg.Encryption.KeyEnv = "NTM_SUPPORT_BUNDLE_MISSING_KEY"
	t.Cleanup(func() { cfg = origCfg })
	output := filepath.Join(dir, "diagnostics.zip")
	existing := []byte("existing output must survive missing-key failure")
	if err := os.WriteFile(output+".enc", existing, 0600); err != nil {
		t.Fatal(err)
	}
	err := runSupportBundle(t.Context(), supportBundleOptions{Output: output})
	if err == nil || !strings.Contains(err.Error(), "encryption required") {
		t.Fatalf("required encryption did not fail closed: %v", err)
	}
	actual, err := os.ReadFile(output + ".enc")
	if err != nil || !bytes.Equal(actual, existing) {
		t.Fatalf("failed encryption modified existing output: %q %v", actual, err)
	}
	cmd := newSupportBundleCmd()
	cmd.SetArgs([]string{"--allow-plaintext", "--include-events=false", "--output", output})
	if err := cmd.ExecuteContext(t.Context()); err != nil {
		t.Fatalf("explicit plaintext export: %v", err)
	}
	verified, err := bundle.Verify(output)
	if err != nil || !verified.Valid || verified.Encrypted {
		t.Fatalf("plaintext override output: result=%+v error=%v", verified, err)
	}
	if !cfg.Encryption.Enabled {
		t.Fatal("local override changed the configured encryption policy")
	}
}

func TestSupportBundleConfigNeverExportsEncryptionCredentials(t *testing.T) {
	t.Parallel()
	configuration := config.Default()
	credential := strings.Repeat("42", 32)
	configuration.Encryption.Keyring = map[string]string{"current": credential}
	configuration.Encryption.KeyCommand = "printf key-command-secret"
	data, err := exportBundleConfigTOML(configuration, nil)
	if err != nil {
		t.Fatal(err)
	}
	if bytes.Contains(data, []byte(credential)) || bytes.Contains(data, []byte("key-command-secret")) {
		t.Fatal("unencrypted credential escaped into the effective config export")
	}
	if configuration.Encryption.Keyring["current"] != credential || configuration.Encryption.KeyCommand != "printf key-command-secret" {
		t.Fatal("export mutated the live encryption configuration")
	}
}

// The diagnostic override authorizes only the requested export. Exercise the
// production startup hook, because command-local tests cannot catch a global
// persistence policy being disabled before the bundle command runs (bd-vbnrd).
func TestSupportBundleStartupKeepsOtherPersistenceEncrypted(t *testing.T) {
	for _, position := range []string{"after subcommand", "before subcommand"} {
		t.Run(position, func(t *testing.T) {
			isolateSupportBundleToolPATH(t)
			resetFlags()
			t.Cleanup(resetFlags)
			startup.ResetConfig()
			t.Cleanup(startup.ResetConfig)
			dir := t.TempDir()
			t.Chdir(dir)
			t.Setenv("HOME", dir)
			t.Setenv("XDG_CONFIG_HOME", filepath.Join(dir, "config"))
			t.Setenv("XDG_DATA_HOME", filepath.Join(dir, "data"))
			t.Setenv("NTM_CONFIG", "")
			t.Setenv("NTM_SUPPORT_BUNDLE_MISSING_KEY", "")
			configPath := filepath.Join(dir, "encryption.toml")
			settings := "[encryption]\nenabled = true\nkey_source = 'env'\nkey_env = 'NTM_SUPPORT_BUNDLE_MISSING_KEY'\nkey_format = 'hex'\n"
			if err := os.WriteFile(configPath, []byte(settings), 0600); err != nil {
				t.Fatal(err)
			}
			oldCfg, oldCfgFile := cfg, cfgFile
			cfg = nil
			t.Cleanup(func() {
				cfg, cfgFile = oldCfg, oldCfgFile
				history.SetEncryptionConfig(nil)
				events.SetEncryptionConfig(nil)
				checkpoint.SetEncryptionConfig(nil)
				bundle.SetEncryptionConfig(nil)
			})
			commandRoot := &cobra.Command{Use: "ntm", PersistentPreRunE: rootCmd.PersistentPreRunE}
			commandRoot.PersistentFlags().StringVar(&cfgFile, "config", "", "config file")
			commandRoot.PersistentFlags().BoolVar(&jsonOutput, "json", false, "JSON output")
			commandRoot.PersistentFlags().BoolVar(&allowPlaintextFlag, "allow-plaintext", false, "allow plaintext")
			commandRoot.AddCommand(newSupportBundleCmd())
			output := filepath.Join(dir, "diagnostics.zip")
			args := []string{"--config", configPath, "--json"}
			if position == "before subcommand" {
				args = append(args, "--allow-plaintext", "support-bundle")
			} else {
				args = append(args, "support-bundle", "--allow-plaintext")
			}
			args = append(args, "--include-events=false", "--output", output)
			stdout, err := captureStdout(t, func() error {
				commandRoot.SetArgs(args)
				return commandRoot.ExecuteContext(t.Context())
			})
			if err != nil {
				t.Fatalf("explicit plaintext export with unavailable key: %v\n%s", err, stdout)
			}
			var result BundleResult
			if err := json.Unmarshal([]byte(stdout), &result); err != nil || !result.Success || result.Encrypted {
				t.Fatalf("plaintext export response: result=%+v error=%v", result, err)
			}
			verified, err := bundle.Verify(output)
			if err != nil || !verified.Valid || verified.Encrypted {
				t.Fatalf("plaintext export invalid: result=%+v error=%v", verified, err)
			}
			if cfg == nil || !cfg.Encryption.Enabled {
				t.Fatal("local export disabled the configured encryption policy")
			}
			err = history.Append(&history.HistoryEntry{ID: "must-refuse", Prompt: "private history", Timestamp: time.Now(), Source: history.SourceCLI})
			if !encryption.IsKind(err, encryption.ErrInvalidKey) {
				t.Fatalf("bundle override authorized unrelated history persistence: %v", err)
			}
			data, err := os.ReadFile(history.StoragePath())
			if err != nil && !os.IsNotExist(err) {
				t.Fatal(err)
			}
			if len(data) != 0 {
				t.Fatal("bundle override wrote unrelated history in plaintext")
			}
			storage := &checkpoint.Storage{BaseDir: filepath.Join(dir, "checkpoints")}
			if err := storage.SaveGitStatus("diagnostic-test", "checkpoint", "private status"); err == nil {
				t.Fatal("bundle override authorized unrelated checkpoint persistence")
			}
			statusPath := filepath.Join(storage.CheckpointDir("diagnostic-test", "checkpoint"), checkpoint.GitStatusFile)
			if _, err := os.Stat(statusPath); !os.IsNotExist(err) {
				t.Fatalf("bundle override published unrelated checkpoint: %v", err)
			}
			policy := bundle.ActiveEncryptionConfig()
			if policy == nil || !policy.Enabled || len(policy.EncryptKey) != 0 {
				t.Fatal("bundle override removed the required policy for other bundle generators")
			}
		})
	}
}

func TestSupportBundleCollectsEncryptedEventsWithRotatedKeys(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("HOME", dir)
	origCfg := cfg
	cfg = config.Default()
	oldKey := bytes.Repeat([]byte{0x29}, encryption.KeySize)
	cfg.Encryption.ActiveKeyID = "new"
	cfg.Encryption.Keyring = map[string]string{
		"old": hex.EncodeToString(oldKey),
		"new": strings.Repeat("42", encryption.KeySize),
	}
	t.Cleanup(func() { cfg = origCfg })
	event, err := json.Marshal(map[string]any{"timestamp": time.Now().UTC(), "type": "session_created", "session": "encrypted-event"})
	if err != nil {
		t.Fatal(err)
	}
	encoded, err := encryption.EncryptLine(oldKey, event)
	if err != nil {
		t.Fatal(err)
	}
	eventsPath := filepath.Join(dir, ".config", "ntm", "analytics", "events.jsonl")
	if err := os.MkdirAll(filepath.Dir(eventsPath), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(eventsPath, append(encoded, '\n'), 0600); err != nil {
		t.Fatal(err)
	}
	data, err := collectBundleEvents("2h", nil)
	if err != nil || !bytes.Equal(bytes.TrimSpace(data), event) {
		t.Fatalf("encrypted event omitted: data=%s error=%v", data, err)
	}
	delete(cfg.Encryption.Keyring, "old")
	if _, err := collectBundleEvents("2h", nil); err == nil {
		t.Fatal("unreadable encrypted events were silently discarded")
	}
}

func TestSupportBundleEncryptionOverridesStayLocal(t *testing.T) {
	root := &cobra.Command{Use: "ntm"}
	bundleCommand := newSupportBundleCmd()
	root.AddCommand(bundleCommand)
	if !supportBundleHandlesEncryption(bundleCommand) {
		t.Fatal("direct support-bundle command does not own its export policy")
	}
	other := &cobra.Command{Use: "send"}
	root.AddCommand(other)
	if supportBundleHandlesEncryption(other) || supportBundleHandlesEncryption(root) || supportBundleHandlesEncryption(nil) {
		t.Fatal("support bundle override applies to an unrelated command")
	}
	nested := newSupportBundleCmd()
	other.AddCommand(nested)
	if supportBundleHandlesEncryption(nested) {
		t.Fatal("nested command can bypass startup encryption")
	}
	for _, args := range [][]string{
		{"--encrypt", "--allow-plaintext", "-o", "unused.zip"},
		{"--verify", "unused.zip.enc", "--allow-plaintext"},
		{"--decrypt", "unused.zip.enc", "--encrypt", "-o", "unused.zip"},
	} {
		cmd := newSupportBundleCmd()
		cmd.SetArgs(args)
		if err := cmd.ExecuteContext(t.Context()); err == nil {
			t.Fatalf("accepted conflicting encryption flags: %v", args)
		}
	}
}

func TestSupportBundleCreateAndVerify(t *testing.T) {
	isolateSupportBundleToolPATH(t)
	tmpDir := t.TempDir()
	t.Setenv("HOME", tmpDir)

	origCfg := cfg
	cfg = config.Default()
	t.Cleanup(func() { cfg = origCfg })

	outputPath := filepath.Join(tmpDir, "diag-bundle.zip")
	err := runSupportBundle(t.Context(), supportBundleOptions{
		Output:          outputPath,
		Lines:           50,
		MaxSize:         10 * 1024 * 1024,
		IncludeSessions: false,
		IncludeEvents:   true,
	})
	if err != nil {
		t.Fatalf("runSupportBundle(create) error = %v", err)
	}

	verRes, err := bundle.Verify(outputPath)
	if err != nil {
		t.Fatalf("bundle.Verify() error = %v", err)
	}
	if !verRes.Valid {
		t.Fatalf("bundle.Verify() = %+v, want valid bundle", verRes)
	}
	if verRes.Manifest == nil {
		t.Fatal("expected non-nil manifest")
	}
	if verRes.Manifest.FileCount() < 2 {
		t.Fatalf("FileCount() = %d, want >= 2 (versions.json + doctor.json)", verRes.Manifest.FileCount())
	}
	if verRes.Manifest.TotalSize() <= 0 {
		t.Fatalf("TotalSize() = %d, want > 0", verRes.Manifest.TotalSize())
	}

	// Verify via CLI --verify flag
	if err := runSupportBundle(t.Context(), supportBundleOptions{
		Verify: outputPath,
	}); err != nil {
		t.Fatalf("runSupportBundle(--verify) error = %v", err)
	}
}

func TestSupportBundleVerifyDetectsTamperedArchive(t *testing.T) {
	tmpDir := t.TempDir()
	tamperedPath := filepath.Join(tmpDir, "tampered.zip")

	f, err := os.Create(tamperedPath)
	if err != nil {
		t.Fatalf("create zip: %v", err)
	}
	zw := zip.NewWriter(f)

	m := bundle.NewManifest("v1.0.0")
	m.AddFile(bundle.FileEntry{
		Path:        "versions.json",
		SHA256:      bundle.HashBytes([]byte(`{"ntm":"v1.0.0"}`)),
		SizeBytes:   16,
		ContentType: bundle.ContentTypeMetadata,
	})
	mBytes, err := json.Marshal(m)
	if err != nil {
		t.Fatalf("marshal manifest: %v", err)
	}
	mw, _ := zw.Create(bundle.ManifestFileName)
	_, _ = mw.Write(mBytes)

	// Write tampered payload whose checksum does not match manifest
	vw, _ := zw.Create("versions.json")
	_, _ = vw.Write([]byte(`{"ntm":"tampered"}`))
	_ = zw.Close()
	_ = f.Close()

	err = runSupportBundle(t.Context(), supportBundleOptions{
		Verify:    tamperedPath,
		RobotMode: true,
	})
	if !errors.Is(err, errJSONFailure) {
		t.Fatalf("runSupportBundle(--verify tampered --json) error = %v, want errJSONFailure", err)
	}

	err = runSupportBundle(t.Context(), supportBundleOptions{
		Verify: tamperedPath,
	})
	if err == nil || !strings.Contains(err.Error(), "bundle verification failed") {
		t.Fatalf("runSupportBundle(--verify tampered) error = %v, want verification failure", err)
	}
}

// robotSupportBundleRun is one `ntm --robot-support-bundle` run in a
// subprocess through the real robot dispatch, with its own HOME and
// XDG_CONFIG_HOME, and the archive it wrote.
type robotSupportBundleRun struct {
	Success          bool   `json:"success"`
	Path             string `json:"path"`
	RedactionSummary *struct {
		Mode           string         `json:"mode"`
		CategoryCounts map[string]int `json:"category_counts"`
	} `json:"redaction_summary"`
	entries map[string]string
}

// runRobotSupportBundle runs the bundle with HOME=root/home,
// XDG_CONFIG_HOME=root/config and cwd dir (root when empty), plus env
// overrides and extra arguments.
func runRobotSupportBundle(t *testing.T, root, dir string, env []string, args ...string) robotSupportBundleRun {
	t.Helper()
	emptyBin := filepath.Join(root, "bin")
	for _, d := range []string{filepath.Join(root, "data"), emptyBin} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if dir == "" {
		dir = root
	}
	bundlePath := filepath.Join(t.TempDir(), "bundle.zip")
	rawArgs, err := json.Marshal(append([]string{"--robot-support-bundle", "--bundle-output=" + bundlePath}, args...))
	if err != nil {
		t.Fatal(err)
	}
	cmd := exec.CommandContext(t.Context(), os.Args[0], "-test.run=^TestRobotProcessContractHelper$")
	cmd.Dir = dir
	cmd.Env = envWithOverrides(os.Environ(), append([]string{
		"HOME=" + filepath.Join(root, "home"),
		"XDG_CONFIG_HOME=" + filepath.Join(root, "config"),
		"XDG_DATA_HOME=" + filepath.Join(root, "data"),
		"PATH=" + emptyBin,
		"NTM_NO_COLOR=1",
		"NTM_CONFIG=",
		"NTM_ROBOT_FORMAT=json",
		"NTM_OUTPUT_FORMAT=",
		"TOON_DEFAULT_FORMAT=",
		"NTM_ROBOT_VERBOSITY=",
		"NTM_ROBOT_CONTRACT_ARGS=" + string(rawArgs),
	}, env...)...)
	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	if err := cmd.Run(); err != nil {
		t.Fatalf("robot support bundle: %v\nstdout=%s\nstderr=%s", err, stdout.String(), stderr.String())
	}
	var out robotSupportBundleRun
	if err := json.Unmarshal(stdout.Bytes(), &out); err != nil || !out.Success || out.Path != bundlePath {
		t.Fatalf("robot support bundle output = %s (decode err %v)", stdout.String(), err)
	}

	archive, err := zip.OpenReader(bundlePath)
	if err != nil {
		t.Fatalf("open bundle: %v", err)
	}
	defer archive.Close()
	out.entries = map[string]string{}
	for _, entry := range archive.File {
		reader, err := entry.Open()
		if err != nil {
			t.Fatalf("open %s: %v", entry.Name, err)
		}
		content, err := io.ReadAll(reader)
		_ = reader.Close()
		if err != nil {
			t.Fatalf("read %s: %v", entry.Name, err)
		}
		out.entries[entry.Name] = string(content)
	}
	return out
}

func writeBundleFixtureFile(t *testing.T, path, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
}

// bd-tz651: `ntm --robot-support-bundle` must apply the operator's [redaction]
// rules, as `ntm support-bundle` and the serve endpoint do. This runs the real
// robot dispatch in a subprocess with only a config file: a custom
// extra_patterns category the built-in detectors do not know, and a value in
// that same loaded config (collected as config/config.toml) carrying a
// matching token.
func TestRobotSupportBundleAppliesConfiguredRedactionPatterns(t *testing.T) {
	t.Parallel()
	const ticketRef = "ZZTOK-48151623" // synthetic; matches only the custom INTERNAL_TICKET pattern
	root := t.TempDir()
	configTOML := "projects_base = \"/srv/" + ticketRef + "\"\n\n[redaction.extra_patterns]\nINTERNAL_TICKET = [\"ZZTOK-[0-9]{8}\"]\n"
	writeBundleFixtureFile(t, filepath.Join(root, "config", "ntm", "config.toml"), configTOML)

	out := runRobotSupportBundle(t, root, "", nil)
	for name, content := range out.entries {
		if strings.Contains(content, ticketRef) {
			t.Errorf("bundle entry %s carries the custom-pattern match in clear:\n%s", name, content)
		}
	}
	if _, collected := out.entries["config/config.toml"]; !collected {
		t.Fatalf("fixture premise: the bundle did not collect the loaded config; entries %v", mapKeys(out.entries))
	}
	if out.RedactionSummary == nil || out.RedactionSummary.Mode != "redact" || out.RedactionSummary.CategoryCounts["INTERNAL_TICKET"] == 0 {
		t.Fatalf("redaction summary = %+v, want the custom INTERNAL_TICKET category counted in redact mode", out.RedactionSummary)
	}
}

// bd-4j22a: the robot bundle collected ~/.ntm/config.toml (and palettes.yaml
// and themes.yaml, which ntm never reads), while ntm loads its config from
// --config, NTM_CONFIG, $XDG_CONFIG_HOME/ntm or ~/.config/ntm, so a bundle
// omitted the live config. Through the real robot dispatch, each way of
// selecting the config yields that file as config/config.toml, redacted and
// without encryption credentials, never the ~/.ntm decoy; the project overlay
// ntm merged from the working directory is config/project.toml.
func TestRobotSupportBundleCollectsTheLoadedConfig(t *testing.T) {
	t.Parallel()
	const (
		decoy  = "DOT-NTM-DECOY"
		secret = "sk-ant-api03-" + "AbCdEfGhIjKlMnOpQrStUvWxYz0123456789AbCdEfGhIjKl" // synthetic Anthropic-shaped key
	)
	live := func(marker string) string {
		return "projects_base = \"/srv/" + marker + "\"\n\n[encryption]\nkey_command = \"echo " + secret + "\"\n\n[agents]\nclaude = \"claude --api-key " + secret + "\"\n"
	}
	seed := func(t *testing.T) string {
		t.Helper()
		root := t.TempDir()
		writeBundleFixtureFile(t, filepath.Join(root, "home", ".ntm", "config.toml"), "projects_base = \"/srv/"+decoy+"\"\n")
		writeBundleFixtureFile(t, filepath.Join(root, "home", ".ntm", "palettes.yaml"), "accent: "+decoy+"\n")
		return root
	}
	assertLoaded := func(t *testing.T, out robotSupportBundleRun, marker string) {
		t.Helper()
		got, ok := out.entries["config/config.toml"]
		if !ok || !strings.Contains(got, marker) {
			t.Fatalf("config/config.toml = %q (present %t), want the loaded config carrying %s; entries %v", got, ok, marker, mapKeys(out.entries))
		}
		for name, content := range out.entries {
			if strings.Contains(content, decoy) {
				t.Errorf("bundle entry %s came from the ~/.ntm decoy:\n%s", name, content)
			}
			if strings.Contains(content, secret) {
				t.Errorf("bundle entry %s carries the key in clear:\n%s", name, content)
			}
		}
		if strings.Contains(got, "key_command") {
			t.Errorf("config/config.toml exported the encryption key_command:\n%s", got)
		}
		for _, name := range []string{"config/palettes.yaml", "config/themes.yaml"} {
			if _, ok := out.entries[name]; ok {
				t.Errorf("bundle collected %s, a file ntm never loads", name)
			}
		}
	}

	t.Run("XDG_CONFIG_HOME", func(t *testing.T) {
		t.Parallel()
		root := seed(t)
		writeBundleFixtureFile(t, filepath.Join(root, "config", "ntm", "config.toml"), live("XDG-LIVE"))
		out := runRobotSupportBundle(t, root, "", nil)
		assertLoaded(t, out, "XDG-LIVE")
		if _, ok := out.entries["config/project.toml"]; ok {
			t.Fatalf("a working directory with no project overlay produced config/project.toml: %v", mapKeys(out.entries))
		}
	})
	t.Run("default ~/.config without XDG_CONFIG_HOME", func(t *testing.T) {
		t.Parallel()
		root := seed(t)
		writeBundleFixtureFile(t, filepath.Join(root, "home", ".config", "ntm", "config.toml"), live("DOTCONFIG-LIVE"))
		assertLoaded(t, runRobotSupportBundle(t, root, "", []string{"XDG_CONFIG_HOME="}), "DOTCONFIG-LIVE")
	})
	t.Run("NTM_CONFIG", func(t *testing.T) {
		t.Parallel()
		root := seed(t)
		explicit := filepath.Join(root, "elsewhere", "ntm.toml")
		writeBundleFixtureFile(t, explicit, live("NTM-CONFIG-LIVE"))
		writeBundleFixtureFile(t, filepath.Join(root, "config", "ntm", "config.toml"), live("XDG-NOT-SELECTED"))
		out := runRobotSupportBundle(t, root, "", []string{"NTM_CONFIG=" + explicit})
		assertLoaded(t, out, "NTM-CONFIG-LIVE")
		if strings.Contains(out.entries["config/config.toml"], "XDG-NOT-SELECTED") {
			t.Fatal("bundle collected the XDG config although NTM_CONFIG selected another")
		}
	})
	t.Run("--config flag", func(t *testing.T) {
		t.Parallel()
		root := seed(t)
		explicit := filepath.Join(root, "elsewhere", "flag.toml")
		writeBundleFixtureFile(t, explicit, live("FLAG-LIVE"))
		writeBundleFixtureFile(t, filepath.Join(root, "config", "ntm", "config.toml"), live("XDG-NOT-SELECTED"))
		out := runRobotSupportBundle(t, root, "", nil, "--config="+explicit)
		assertLoaded(t, out, "FLAG-LIVE")
		if strings.Contains(out.entries["config/config.toml"], "XDG-NOT-SELECTED") {
			t.Fatal("bundle collected the XDG config although --config selected another")
		}
	})
	t.Run("project overlay", func(t *testing.T) {
		t.Parallel()
		root := seed(t)
		writeBundleFixtureFile(t, filepath.Join(root, "config", "ntm", "config.toml"), live("XDG-LIVE"))
		project := filepath.Join(root, "work", "repo")
		writeBundleFixtureFile(t, filepath.Join(project, ".ntm", "config.toml"), "[project]\nname = \"PROJECT-OVERLAY\"\n\n[agents]\nclaude = \"claude --api-key "+secret+"\"\n")
		nested := filepath.Join(project, "internal", "pkg")
		if err := os.MkdirAll(nested, 0o755); err != nil {
			t.Fatal(err)
		}
		out := runRobotSupportBundle(t, root, nested, nil)
		assertLoaded(t, out, "XDG-LIVE")
		if got := out.entries["config/project.toml"]; !strings.Contains(got, "PROJECT-OVERLAY") {
			t.Fatalf("config/project.toml = %q, want the overlay ntm merged from the working directory's project", got)
		}
	})
}

func mapKeys(m map[string]string) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	return keys
}

// Synthetic credentials for every credential-bearing key in the ntm config
// (agent_mail.token and URL userinfo/query, notifications.webhook url and
// headers, command_hooks env). Several have shapes the regex detectors do
// not recognize (a dotted token, a Slack-style webhook path, a header value),
// and the rest are detected only by GENERIC_SECRET, which an operator can
// disable. The Slack URL is concatenated so the literal never appears whole.
var bundleConfigCredentials = []string{
	"am.Zq3xY9.T7kP2mW8vR4n",   // agent_mail.token, dotted
	"AmUrlPw-61Qx",             // agent_mail.url userinfo password
	"AmQryTok-83Lz",            // agent_mail.url ?token=
	"WbHk9Zq3xY9T7kP2mW8vR4nL", // notifications.webhook.url path secret
	"YWRtaW46aHVudGVyMjIyMjI=", // headers.Authorization (Basic)
	"XkEy4Qm8Rt2Vw6Yz0Bn3Jc",   // headers.X-API-Key
	"dpl7Hq2Lm9Px4Rs8Tv3Wk5",   // command_hooks[].env.DEPLOY_KEY
}

// bundleConfigReadable are non-secret settings next to those credentials that
// a support bundle exists to show.
var bundleConfigReadable = []string{
	"/srv/KEEP-PROJECTS-BASE",
	"127.0.0.1:1", // agent_mail.url host survives without its credentials
	"KEEP-HOOK-COMMAND",
	"DEPLOY_KEY", // env and header names stay visible, only values are masked
	"X-API-Key",
	"Authorization",
	"<set>",
}

const bundleConfigCredentialTOML = `projects_base = "/srv/KEEP-PROJECTS-BASE"

[agent_mail]
enabled = true
url = "http://am-operator:AmUrlPw-61Qx@127.0.0.1:1/mcp/?token=AmQryTok-83Lz"
token = "am.Zq3xY9.T7kP2mW8vR4n"

[notifications.webhook]
enabled = true
method = "POST"
url = "https://hooks.slack.com/services/` + `T0ABCDEF1/B0ABCDEF2/WbHk9Zq3xY9T7kP2mW8vR4nL"

[notifications.webhook.headers]
Authorization = "Basic YWRtaW46aHVudGVyMjIyMjI="
X-API-Key = "XkEy4Qm8Rt2Vw6Yz0Bn3Jc"

[[command_hooks]]
event = "pre-send"
name = "deploy-gate"
command = "echo KEEP-HOOK-COMMAND"
env = { DEPLOY_KEY = "dpl7Hq2Lm9Px4Rs8Tv3Wk5", LOG_LEVEL = "debug" }
`

func assertBundleEntriesMaskCredentials(t *testing.T, entries map[string]string, configEntry string) {
	t.Helper()
	for name, content := range entries {
		for _, credential := range bundleConfigCredentials {
			if strings.Contains(content, credential) {
				t.Errorf("bundle entry %s carries credential %q in clear:\n%s", name, credential, content)
			}
		}
	}
	got, ok := entries[configEntry]
	if !ok {
		t.Fatalf("bundle omitted %s; entries %v", configEntry, mapKeys(entries))
	}
	for _, readable := range bundleConfigReadable {
		if !strings.Contains(got, readable) {
			t.Errorf("%s lost the non-secret setting %q:\n%s", configEntry, readable, got)
		}
	}
}

// D2: the robot (and serve) support bundle collects the live config file and
// relied on regex redaction for everything except the encryption keyring, so
// credential-bearing values the detectors do not recognize, or that only
// GENERIC_SECRET catches, shipped in clear. Through the real robot dispatch,
// every credential value is masked under the default redaction, with the
// operator's GENERIC_SECRET category disabled, and with --bundle-redact=off;
// the surrounding settings and the project overlay stay readable.
func TestRobotSupportBundleMasksConfigCredentials(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name  string
		extra string
		args  []string
	}{
		{name: "default redaction"},
		{name: "GENERIC_SECRET disabled", extra: "\n[redaction]\nmode = \"redact\"\ndisabled_categories = [\"GENERIC_SECRET\"]\n"},
		{name: "bundle-redact off", args: []string{"--bundle-redact=off"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			root := t.TempDir()
			writeBundleFixtureFile(t, filepath.Join(root, "config", "ntm", "config.toml"), bundleConfigCredentialTOML+tc.extra)
			project := filepath.Join(root, "work", "repo")
			writeBundleFixtureFile(t, filepath.Join(project, ".ntm", "config.toml"), "[project]\nname = \"KEEP-PROJECT-OVERLAY\"\n\n[integrations]\nagent_mail_project_key = \"KEEP-PROJECT-KEY\"\n")
			out := runRobotSupportBundle(t, root, project, nil, tc.args...)
			assertBundleEntriesMaskCredentials(t, out.entries, "config/config.toml")
			overlay := out.entries["config/project.toml"]
			for _, readable := range []string{"KEEP-PROJECT-OVERLAY", "KEEP-PROJECT-KEY"} {
				if !strings.Contains(overlay, readable) {
					t.Errorf("config/project.toml lost %q:\n%s", readable, overlay)
				}
			}
		})
	}
}

// D2: `ntm support-bundle` exports the effective config and, by default
// ([redaction] mode = "warn") or with --no-redact, ran no redaction over it at
// all, so every credential in it shipped in clear. Every bundle entry must be
// free of the credential values in each mode, with the settings around them
// still readable in config_effective.toml.
func TestSupportBundleMasksConfigCredentials(t *testing.T) {
	isolateSupportBundleToolPATH(t)
	cases := []struct {
		name     string
		noRedact bool
		redact   func(*config.RedactionConfig)
	}{
		{name: "default warn mode"},
		{name: "GENERIC_SECRET disabled", redact: func(r *config.RedactionConfig) {
			r.Mode = "redact"
			r.DisabledCategories = []string{"GENERIC_SECRET"}
		}},
		{name: "no-redact", noRedact: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			tmpDir := t.TempDir()
			t.Setenv("HOME", tmpDir)
			loaded := config.Default()
			if _, err := toml.Decode(bundleConfigCredentialTOML, loaded); err != nil {
				t.Fatalf("fixture config: %v", err)
			}
			if tc.redact != nil {
				tc.redact(&loaded.Redaction)
			}
			origCfg := cfg
			cfg = loaded
			t.Cleanup(func() { cfg = origCfg })

			outputPath := filepath.Join(tmpDir, "diag-bundle.zip")
			if err := runSupportBundle(t.Context(), supportBundleOptions{
				Output:        outputPath,
				Lines:         50,
				MaxSize:       10 * 1024 * 1024,
				NoRedact:      tc.noRedact,
				IncludeEvents: false,
			}); err != nil {
				t.Fatalf("runSupportBundle: %v", err)
			}
			archive, err := zip.OpenReader(outputPath)
			if err != nil {
				t.Fatalf("open bundle: %v", err)
			}
			defer archive.Close()
			entries := map[string]string{}
			for _, entry := range archive.File {
				reader, err := entry.Open()
				if err != nil {
					t.Fatalf("open %s: %v", entry.Name, err)
				}
				content, err := io.ReadAll(reader)
				_ = reader.Close()
				if err != nil {
					t.Fatalf("read %s: %v", entry.Name, err)
				}
				entries[entry.Name] = string(content)
			}
			assertBundleEntriesMaskCredentials(t, entries, "config_effective.toml")
			if loaded.AgentMail.Token != "am.Zq3xY9.T7kP2mW8vR4n" || loaded.Notifications.Webhook.Headers["X-API-Key"] != "XkEy4Qm8Rt2Vw6Yz0Bn3Jc" || loaded.CommandHooks[0].Env["DEPLOY_KEY"] != "dpl7Hq2Lm9Px4Rs8Tv3Wk5" {
				t.Fatal("export mutated the live configuration")
			}
		})
	}
}

// runSupportBundleCommandEntries runs `ntm support-bundle` in process with
// the package-level cfg set to loaded and returns the archive's entries.
func runSupportBundleCommandEntries(t *testing.T, loaded *config.Config, noRedact bool) map[string]string {
	t.Helper()
	origCfg := cfg
	cfg = loaded
	t.Cleanup(func() { cfg = origCfg })
	outputPath := filepath.Join(t.TempDir(), "diag-bundle.zip")
	if err := runSupportBundle(t.Context(), supportBundleOptions{
		Output:   outputPath,
		Lines:    50,
		MaxSize:  10 * 1024 * 1024,
		NoRedact: noRedact,
	}); err != nil {
		t.Fatalf("runSupportBundle: %v", err)
	}
	archive, err := zip.OpenReader(outputPath)
	if err != nil {
		t.Fatalf("open bundle: %v", err)
	}
	defer archive.Close()
	entries := map[string]string{}
	for _, entry := range archive.File {
		reader, err := entry.Open()
		if err != nil {
			t.Fatalf("open %s: %v", entry.Name, err)
		}
		content, err := io.ReadAll(reader)
		_ = reader.Close()
		if err != nil {
			t.Fatalf("read %s: %v", entry.Name, err)
		}
		entries[entry.Name] = string(content)
	}
	return entries
}

// bd-ucwyq: a webhook payload template carrying a service's credentials (a
// Pushover body) and credentials used as key names (a token-shaped header or
// env variable name, a token as a model alias name) shipped in clear from
// both the robot bundle (the raw config file) and `ntm support-bundle` (the
// effective config). With redaction off, so only the by-key scrub stands
// between them and the archive, each is masked while the template's summary
// and the ordinary names next to them stay readable.
const bundleTemplateKeyNameTOML = `[notifications.webhook]
enabled = true
template = '{"token":"aPoTk7Zq3xY9T7kP2mW8vR4nLqE5sB","user":"uPoUs3Hd8Jk2Lm9Qw4Er6Ty1Ui0OpZ","message":"{{.Message}}"}'

[notifications.webhook.headers]
"X-Token-Zq3xY9T7kP2mHd" = "1"
Content-Type = "application/json"

[[command_hooks]]
event = "pre-send"
name = "deploy-gate"
command = "echo KEEP-HOOK-COMMAND"
env = { "Ev7Zq3xY9T7kP2mW8vR4nLq" = "1", DEPLOY_KEY = "x" }

[models.claude]
"AlAbCdEfGhIjKlMnOpQrStUvWx1234" = "claude-opus-4-5"

[models.context_limits]
"claude-3-5-sonnet-20241022" = 200000
`

func assertBundleMasksTemplateAndKeyNames(t *testing.T, entries map[string]string, configEntry string) {
	t.Helper()
	for name, content := range entries {
		for _, credential := range []string{
			"aPoTk7Zq3xY9T7kP2mW8vR4nLqE5sB", "uPoUs3Hd8Jk2Lm9Qw4Er6Ty1Ui0OpZ", // template text
			"Zq3xY9T7kP2mHd", "Ev7Zq3xY9T7kP2mW8vR4nLq", "AlAbCdEfGhIjKlMnOpQrStUvWx1234", // key names
		} {
			if strings.Contains(content, credential) {
				t.Errorf("bundle entry %s carries credential %q in clear:\n%s", name, credential, content)
			}
		}
	}
	got, ok := entries[configEntry]
	if !ok {
		t.Fatalf("bundle omitted %s; entries %v", configEntry, mapKeys(entries))
	}
	var fixture struct {
		Notifications struct {
			Webhook struct {
				Template string `toml:"template"`
			} `toml:"webhook"`
		} `toml:"notifications"`
	}
	if _, err := toml.Decode(bundleTemplateKeyNameTOML, &fixture); err != nil {
		t.Fatal(err)
	}
	summary := fmt.Sprintf("%s (%d-byte template; fields .Message)", bundle.ConfigCredentialMarker, len(fixture.Notifications.Webhook.Template))
	for _, readable := range []string{summary, "Content-Type", "DEPLOY_KEY", "claude-3-5-sonnet-20241022", "KEEP-HOOK-COMMAND"} {
		if !strings.Contains(got, readable) {
			t.Errorf("%s lost the non-secret %q:\n%s", configEntry, readable, got)
		}
	}
}

func TestRobotSupportBundleMasksTemplateAndKeyNameCredentials(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	writeBundleFixtureFile(t, filepath.Join(root, "config", "ntm", "config.toml"), bundleTemplateKeyNameTOML)
	out := runRobotSupportBundle(t, root, "", nil, "--bundle-redact=off")
	assertBundleMasksTemplateAndKeyNames(t, out.entries, "config/config.toml")
}

func TestSupportBundleMasksTemplateAndKeyNameCredentials(t *testing.T) {
	isolateSupportBundleToolPATH(t)
	t.Setenv("HOME", t.TempDir())
	loaded := config.Default()
	if _, err := toml.Decode(bundleTemplateKeyNameTOML, loaded); err != nil {
		t.Fatalf("fixture config: %v", err)
	}
	entries := runSupportBundleCommandEntries(t, loaded, true)
	assertBundleMasksTemplateAndKeyNames(t, entries, "config_effective.toml")
}

// bd-ucwyq: bundle.ScrubConfigTOML scrubs TOML only, and no support bundle
// collects a YAML config file today: .ntm.yaml/.ntm.yml (webhooks[].secret,
// webhooks[].url), policy.yaml, or YAML beside config.toml. This holds both
// bundles to that, run from a project holding each with redaction off so a
// collected file would show as written. It must fail before any bundle
// starts collecting YAML without a scrubber for it.
func TestSupportBundlesCollectNoYAMLConfig(t *testing.T) {
	isolateSupportBundleToolPATH(t)
	root := t.TempDir()
	home := filepath.Join(root, "home")
	project := filepath.Join(root, "work", "repo")
	yamlFiles := map[string]string{
		filepath.Join(project, ".ntm.yaml"):                "webhooks:\n  - name: ops\n    url: https://hooks.example.test/YamlHookPath-41Kd\n    events: [agent.error]\n    secret: YamlWebhookSecret-62Rv\n",
		filepath.Join(project, ".ntm.yml"):                 "webhooks:\n  - name: ops\n    url: https://hooks.example.test/YmlHookPath-52Lf\n    secret: YmlWebhookSecret-73Sw\n",
		filepath.Join(project, ".ntm", "policy.yaml"):      "# YamlProjectPolicy-84Tx\nversion: 1\n",
		filepath.Join(home, ".ntm", "policy.yaml"):         "# YamlHomePolicy-95Uy\nversion: 1\n",
		filepath.Join(root, "config", "ntm", "hooks.yaml"): "# YamlConfigDir-06Vz\n",
	}
	markers := []string{"YamlHookPath-41Kd", "YamlWebhookSecret-62Rv", "YmlHookPath-52Lf", "YmlWebhookSecret-73Sw",
		"YamlProjectPolicy-84Tx", "YamlHomePolicy-95Uy", "YamlConfigDir-06Vz"}
	for path, content := range yamlFiles {
		writeBundleFixtureFile(t, path, content)
	}
	writeBundleFixtureFile(t, filepath.Join(root, "config", "ntm", "config.toml"), "projects_base = \"/srv/KEEP-YAML-GUARD\"\n")
	writeBundleFixtureFile(t, filepath.Join(project, ".ntm", "config.toml"), "[project]\nname = \"KEEP-YAML-GUARD-OVERLAY\"\n")

	assertNoYAML := func(t *testing.T, bundleName string, entries map[string]string) {
		t.Helper()
		for name, content := range entries {
			lower := strings.ToLower(name)
			if strings.HasSuffix(lower, ".yaml") || strings.HasSuffix(lower, ".yml") {
				t.Errorf("%s collected the YAML file %s. bundle.ScrubConfigTOML scrubs TOML only: a bundle that collects YAML config (.ntm.yaml webhooks[].secret and url) needs a YAML scrubber with the same key rules first (bd-ucwyq)", bundleName, name)
			}
			for _, marker := range markers {
				if strings.Contains(content, marker) {
					t.Errorf("%s entry %s carries %q from a YAML config file. bundle.ScrubConfigTOML scrubs TOML only: a bundle that collects YAML config (.ntm.yaml webhooks[].secret and url) needs a YAML scrubber with the same key rules first (bd-ucwyq)", bundleName, name, marker)
				}
			}
		}
	}

	t.Run("robot", func(t *testing.T) {
		out := runRobotSupportBundle(t, root, project, nil, "--bundle-redact=off")
		// Premise: the bundle read config from the same home, config dir and
		// project that hold the YAML files.
		if !strings.Contains(out.entries["config/config.toml"], "KEEP-YAML-GUARD") || !strings.Contains(out.entries["config/project.toml"], "KEEP-YAML-GUARD-OVERLAY") {
			t.Fatalf("fixture premise: the robot bundle did not collect the config beside the YAML files; entries %v", mapKeys(out.entries))
		}
		assertNoYAML(t, "the robot support bundle", out.entries)
	})
	t.Run("support-bundle command", func(t *testing.T) {
		t.Setenv("HOME", home)
		t.Setenv("XDG_CONFIG_HOME", filepath.Join(root, "config"))
		t.Chdir(project)
		loaded := config.Default()
		loaded.ProjectsBase = "/srv/KEEP-YAML-GUARD"
		entries := runSupportBundleCommandEntries(t, loaded, true)
		if !strings.Contains(entries["config_effective.toml"], "KEEP-YAML-GUARD") {
			t.Fatalf("fixture premise: the bundle did not export the effective config; entries %v", mapKeys(entries))
		}
		assertNoYAML(t, "ntm support-bundle", entries)
	})
}
