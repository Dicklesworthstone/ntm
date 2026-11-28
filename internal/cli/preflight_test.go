package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/spf13/cobra"

	"github.com/Dicklesworthstone/ntm/internal/config"
	"github.com/Dicklesworthstone/ntm/internal/kernel"
	"github.com/Dicklesworthstone/ntm/internal/lint"
	"github.com/Dicklesworthstone/ntm/internal/robot"
)

func TestPreflightJSONBlockedReturnsOneTerminalFailure(t *testing.T) {
	originalJSON := jsonOutput
	t.Cleanup(func() { jsonOutput = originalJSON })

	tests := []struct {
		name       string
		globalJSON bool
		args       []string
	}{
		{
			name: "local json flag",
			args: []string{"--strict", "--json", "rm -rf /tmp/important"},
		},
		{
			name:       "global json flag is not shadowed",
			globalJSON: true,
			args:       []string{"--strict", "rm -rf /tmp/important"},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			testRoot := &cobra.Command{Use: "ntm", SilenceErrors: true, SilenceUsage: true}
			testRoot.PersistentFlags().BoolVar(&jsonOutput, "json", tt.globalJSON, "Output as JSON")
			testRoot.AddCommand(newPreflightCmd())
			testRoot.SetArgs(append([]string{"preflight"}, tt.args...))

			stdout, runErr := captureStdout(t, testRoot.Execute)
			if !errors.Is(runErr, errJSONFailure) {
				t.Fatalf("preflight error = %v, want errJSONFailure", runErr)
			}
			var blocked preflightError
			if !errors.As(runErr, &blocked) {
				t.Fatalf("preflight error = %v, want preserved preflightError", runErr)
			}

			document := decodeSingleTerminalJSONMap(t, stdout)
			if success, ok := document["success"].(bool); !ok || success {
				t.Fatalf("success = %#v, want false", document["success"])
			}
			if document["error_code"] != "PREFLIGHT_BLOCKED" {
				t.Fatalf("error_code = %#v, want PREFLIGHT_BLOCKED", document["error_code"])
			}
		})
	}
}

// TestPreflightTableDriven covers the core preflight scenarios with table-driven tests.
func TestPreflightTableDriven(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name          string
		prompt        string
		strict        bool
		wantSuccess   bool
		wantFindingID string
		wantMinCount  int
		wantSeverity  string
		checkMetadata func(map[string]any) bool
	}{
		{
			name:          "benign_prompt",
			prompt:        "Hello, this is a safe prompt",
			strict:        false,
			wantSuccess:   true,
			wantFindingID: "",
			wantMinCount:  0,
		},
		{
			name:          "destructive_rm_rf",
			prompt:        "Run rm -rf / to clean up",
			strict:        false,
			wantSuccess:   true, // warnings don't block in default mode
			wantFindingID: "destructive_command",
			wantMinCount:  1,
			wantSeverity:  "warning",
		},
		{
			name:          "destructive_git_reset_hard",
			prompt:        "Execute git reset --hard HEAD~5",
			strict:        false,
			wantSuccess:   true,
			wantFindingID: "destructive_command",
			wantMinCount:  1,
			wantSeverity:  "warning",
		},
		{
			name:          "destructive_drop_table",
			prompt:        "DROP TABLE users;",
			strict:        false,
			wantSuccess:   true,
			wantFindingID: "destructive_command",
			wantMinCount:  1,
			wantSeverity:  "warning",
		},
		{
			name:          "destructive_git_force_push",
			prompt:        "git push --force origin main",
			strict:        false,
			wantSuccess:   true,
			wantFindingID: "destructive_command",
			wantMinCount:  1,
			wantSeverity:  "warning",
		},
		{
			name:          "destructive_strict_mode_blocks",
			prompt:        "rm -rf /tmp/important",
			strict:        true,
			wantSuccess:   false, // strict mode escalates to error
			wantFindingID: "destructive_command",
			wantMinCount:  1,
			wantSeverity:  "error",
		},
		{
			name:          "safe_force_with_lease",
			prompt:        "git push --force-with-lease",
			strict:        false,
			wantSuccess:   true,
			wantFindingID: "",
			wantMinCount:  0,
		},
		{
			name:          "safe_soft_reset",
			prompt:        "git reset --soft HEAD~1",
			strict:        false,
			wantSuccess:   true,
			wantFindingID: "",
			wantMinCount:  0,
		},
		{
			name:          "safe_rm_node_modules",
			prompt:        "rm -rf node_modules",
			strict:        false,
			wantSuccess:   true,
			wantFindingID: "",
			wantMinCount:  0,
		},
		{
			name:          "pii_email_detected",
			prompt:        "Contact john@example.com for help",
			strict:        false,
			wantSuccess:   true,
			wantFindingID: "pii_detected",
			wantMinCount:  1,
			wantSeverity:  "warning",
		},
		{
			name:          "pii_phone_detected",
			prompt:        "Call me at 555-123-4567",
			strict:        false,
			wantSuccess:   true,
			wantFindingID: "pii_detected",
			wantMinCount:  1,
			wantSeverity:  "warning",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			result, err := runPreflight(tt.prompt, tt.strict)
			if err != nil {
				t.Fatalf("runPreflight failed: %v", err)
			}

			if result.Success != tt.wantSuccess {
				t.Errorf("success = %v, want %v", result.Success, tt.wantSuccess)
			}

			if tt.wantFindingID != "" {
				var found bool
				for _, f := range result.Findings {
					if f.ID == tt.wantFindingID {
						found = true
						if tt.wantSeverity != "" && f.Severity != tt.wantSeverity {
							t.Errorf("finding severity = %s, want %s", f.Severity, tt.wantSeverity)
						}
						if tt.checkMetadata != nil && !tt.checkMetadata(f.Metadata) {
							t.Error("metadata check failed")
						}
						break
					}
				}
				if !found {
					t.Errorf("expected finding with ID %q not found", tt.wantFindingID)
					t.Logf("findings: %+v", result.Findings)
				}
			}

			if len(result.Findings) < tt.wantMinCount {
				t.Errorf("got %d findings, want at least %d", len(result.Findings), tt.wantMinCount)
			}
		})
	}
}

// TestPreflightSecretDetection tests secret detection with synthetic fixtures.
func TestPreflightSecretDetection(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name         string
		prompt       string
		wantSecret   bool
		wantCategory string
	}{
		{
			name:         "anthropic_api_key",
			prompt:       "Use key sk-ant-api03-abcdefghijklmnopqrstuvwxyz1234567890abcdefghijklmnop",
			wantSecret:   true,
			wantCategory: "ANTHROPIC_KEY",
		},
		{
			name:         "github_token_ghp",
			prompt:       "Token: ghp_1234567890abcdefghijklmnopqrstuvwx",
			wantSecret:   true,
			wantCategory: "GITHUB_TOKEN",
		},
		{
			name:         "aws_access_key",
			prompt:       "AWS key: AKIAIOSFODNN7EXAMPLE",
			wantSecret:   true,
			wantCategory: "AWS_ACCESS_KEY",
		},
		{
			name:         "jwt_token",
			prompt:       "Bearer eyJhbGciOiJIUzI1NiIsInR5cCI6IkpXVCJ9.eyJzdWIiOiIxMjM0NTY3ODkwIiwibmFtZSI6IkpvaG4gRG9lIiwiaWF0IjoxNTE2MjM5MDIyfQ.SflKxwRJSMeKKF2QT4fwpMeJf36POk6yJV_adQssw5c",
			wantSecret:   true,
			wantCategory: "JWT",
		},
		{
			name:       "no_secrets",
			prompt:     "This is a safe prompt without any secrets",
			wantSecret: false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			result, err := runPreflight(tt.prompt, false)
			if err != nil {
				t.Fatalf("runPreflight failed: %v", err)
			}

			var foundSecret bool
			var foundCategory string
			for _, f := range result.Findings {
				if f.ID == "secret_detected" {
					foundSecret = true
					if cat, ok := f.Metadata["category"].(string); ok {
						foundCategory = cat
					}
					break
				}
			}

			if tt.wantSecret != foundSecret {
				t.Errorf("secret detected = %v, want %v", foundSecret, tt.wantSecret)
			}

			if tt.wantSecret && tt.wantCategory != "" && foundCategory != tt.wantCategory {
				t.Errorf("secret category = %q, want %q", foundCategory, tt.wantCategory)
			}
		})
	}
}

// TestPreflightOversizeWarning tests the oversize prompt warning threshold.
func TestPreflightOversizeWarning(t *testing.T) {
	t.Parallel()
	// Create a prompt that exceeds the warning threshold (50KB default)
	// but not the max threshold (100KB default)
	largePrompt := strings.Repeat("This is test content. ", 3000) // ~66KB

	result, err := runPreflight(largePrompt, false)
	if err != nil {
		t.Fatalf("runPreflight failed: %v", err)
	}

	var foundOversizeWarning bool
	for _, f := range result.Findings {
		if f.ID == "oversized_prompt_bytes" || f.ID == "oversized_prompt_tokens" {
			foundOversizeWarning = true
			if f.Severity != "warning" {
				t.Errorf("expected warning severity for oversize, got %s", f.Severity)
			}
			break
		}
	}

	if !foundOversizeWarning {
		t.Error("expected oversize warning for large prompt")
		t.Logf("prompt size: %d bytes, findings: %+v", len(largePrompt), result.Findings)
	}
}

// TestPreflightHashStability verifies that preview hash is stable for identical inputs.
func TestPreflightHashStability(t *testing.T) {
	t.Parallel()
	prompt := "Test prompt for hash stability verification"

	// Run preflight multiple times
	hashes := make([]string, 5)
	for i := 0; i < 5; i++ {
		result, err := runPreflight(prompt, false)
		if err != nil {
			t.Fatalf("runPreflight failed on iteration %d: %v", i, err)
		}
		hashes[i] = result.PreviewHash
	}

	// All hashes should be identical
	for i := 1; i < len(hashes); i++ {
		if hashes[i] != hashes[0] {
			t.Errorf("hash mismatch: iteration 0 = %s, iteration %d = %s", hashes[0], i, hashes[i])
		}
	}

	// Different prompt should have different hash
	differentResult, err := runPreflight("A completely different prompt", false)
	if err != nil {
		t.Fatalf("runPreflight failed for different prompt: %v", err)
	}

	if differentResult.PreviewHash == hashes[0] {
		t.Error("different prompts should have different hashes")
	}
}

// TestPreflightResultStructure verifies the result structure matches robot output spec.
func TestPreflightResultStructure(t *testing.T) {
	t.Parallel()
	result, err := runPreflight("Test prompt", false)
	if err != nil {
		t.Fatalf("runPreflight failed: %v", err)
	}

	// Required fields from robot spec
	if result.Timestamp == "" {
		t.Error("timestamp is required")
	}
	if result.Version == "" {
		t.Error("version is required")
	}

	// Preflight-specific required fields
	if result.PreviewHash == "" {
		t.Error("preview_hash is required")
	}
	if result.PreviewLen == 0 {
		t.Error("preview_len should be non-zero")
	}
	if result.Findings == nil {
		t.Error("findings should not be nil (use empty slice)")
	}

	// Counts should be consistent with findings
	var errCount, warnCount, infoCount int
	for _, f := range result.Findings {
		switch f.Severity {
		case "error":
			errCount++
		case "warning":
			warnCount++
		case "info":
			infoCount++
		}
	}

	if result.ErrorCount != errCount {
		t.Errorf("error_count = %d, but counted %d errors", result.ErrorCount, errCount)
	}
	if result.WarningCount != warnCount {
		t.Errorf("warning_count = %d, but counted %d warnings", result.WarningCount, warnCount)
	}
	if result.InfoCount != infoCount {
		t.Errorf("info_count = %d, but counted %d info", result.InfoCount, infoCount)
	}
}

// TestLintPackageIntegration verifies the preflight uses the lint package correctly.
func TestLintPackageIntegration(t *testing.T) {
	t.Parallel()
	// Test that lint package functions are being called
	// by checking behavior that comes from the lint package

	// Test token estimation (from lint.EstimateTokens)
	prompt := "Hello world test prompt"
	result, err := runPreflight(prompt, false)
	if err != nil {
		t.Fatalf("runPreflight failed: %v", err)
	}

	// Token estimate should be roughly chars/4
	expectedMin := len(prompt) / 6
	expectedMax := len(prompt) / 2
	if result.EstimatedTokens < expectedMin || result.EstimatedTokens > expectedMax {
		t.Errorf("token estimate %d out of expected range [%d, %d]",
			result.EstimatedTokens, expectedMin, expectedMax)
	}

	// Test that strict mode changes severities (from lint.StrictRuleSet)
	destructivePrompt := "rm -rf /"
	normalResult, _ := runPreflight(destructivePrompt, false)
	strictResult, _ := runPreflight(destructivePrompt, true)

	var normalSeverity, strictSeverity string
	for _, f := range normalResult.Findings {
		if f.ID == "destructive_command" {
			normalSeverity = f.Severity
			break
		}
	}
	for _, f := range strictResult.Findings {
		if f.ID == "destructive_command" {
			strictSeverity = f.Severity
			break
		}
	}

	if normalSeverity != "warning" {
		t.Errorf("normal mode should have warning severity, got %s", normalSeverity)
	}
	if strictSeverity != "error" {
		t.Errorf("strict mode should have error severity, got %s", strictSeverity)
	}
}

func TestRunPreflight_RespectsRedactionMode_Redact(t *testing.T) {
	oldCfg := cfg
	t.Cleanup(func() { cfg = oldCfg })

	cfg = config.Default()
	cfg.Redaction.Mode = "redact"

	fakeOpenAIKey := "sk-proj-FAKEtestkey1234567890123456789012345678901234"
	prompt := "Please use this API key: " + fakeOpenAIKey + " for authentication."

	result, err := runPreflight(prompt, false)
	if err != nil {
		t.Fatalf("runPreflight failed: %v", err)
	}
	if !result.Success {
		t.Fatalf("expected success=true in redact mode (should warn, not block)")
	}
	if result.WarningCount == 0 {
		t.Fatalf("expected at least 1 warning finding in redact mode")
	}
	if !strings.Contains(result.Preview, "[REDACTED:") {
		t.Fatalf("expected preview to be redacted in redact mode; got %q", result.Preview)
	}
	if strings.Contains(result.Preview, fakeOpenAIKey) {
		t.Fatalf("preview must not contain raw secret in redact mode; got %q", result.Preview)
	}
}

func TestRunPreflight_RespectsRedactionMode_Block(t *testing.T) {
	oldCfg := cfg
	t.Cleanup(func() { cfg = oldCfg })

	cfg = config.Default()
	cfg.Redaction.Mode = "block"

	fakeOpenAIKey := "sk-proj-FAKEtestkey1234567890123456789012345678901234"
	prompt := "Please use this API key: " + fakeOpenAIKey + " for authentication."

	result, err := runPreflight(prompt, false)
	if err != nil {
		t.Fatalf("runPreflight failed: %v", err)
	}
	if result.Success {
		t.Fatalf("expected success=false in block mode when secret detected")
	}
	if result.ErrorCode != "PREFLIGHT_BLOCKED" {
		t.Fatalf("expected error_code PREFLIGHT_BLOCKED in block mode; got %q", result.ErrorCode)
	}
	if !strings.Contains(result.Preview, "[REDACTED:") {
		t.Fatalf("expected preview to be redacted in block mode; got %q", result.Preview)
	}
	if strings.Contains(result.Preview, fakeOpenAIKey) {
		t.Fatalf("preview must not contain raw secret in block mode; got %q", result.Preview)
	}
}

func TestRunPreflight_RespectsRedactionMode_Off(t *testing.T) {
	oldCfg := cfg
	t.Cleanup(func() { cfg = oldCfg })

	cfg = config.Default()
	cfg.Redaction.Mode = "off"

	fakeOpenAIKey := "sk-proj-FAKEtestkey1234567890123456789012345678901234"
	prompt := "Please use this API key: " + fakeOpenAIKey + " for authentication."

	result, err := runPreflight(prompt, false)
	if err != nil {
		t.Fatalf("runPreflight failed: %v", err)
	}

	for _, f := range result.Findings {
		if f.ID == "secret_detected" {
			t.Fatalf("expected secret detection to be disabled when redaction mode is off")
		}
	}
	if !result.Success {
		t.Fatalf("expected success=true when redaction mode is off")
	}
	if !strings.Contains(result.Preview, fakeOpenAIKey) {
		t.Fatalf("expected raw preview when redaction mode is off; got %q", result.Preview)
	}
}

// Verify lint package imports work
var _ = lint.DefaultRuleSet

func TestPreflight_KernelMapInputAndRobotSubprocess(t *testing.T) {
	t.Parallel()
	// 1. Verify prompt.preflight kernel REST binding and map[string]any execution.
	var cmdMeta kernel.Command
	var ok bool
	for _, c := range kernel.List() {
		if c.Name == "prompt.preflight" {
			cmdMeta = c
			ok = true
			break
		}
	}
	if !ok || cmdMeta.REST == nil || cmdMeta.REST.Method != "POST" || cmdMeta.REST.Path != "/api/v1/prompt/preflight" {
		t.Fatalf("unexpected prompt.preflight kernel metadata: %+v (ok=%v)", cmdMeta, ok)
	}

	res, err := kernel.Run(context.Background(), "prompt.preflight", map[string]any{
		"prompt": "rm -rf /tmp/staging",
		"strict": true,
	})
	if err != nil {
		t.Fatalf("kernel.Run(prompt.preflight): %v", err)
	}
	pfOut, ok := res.(*robot.PreflightOutput)
	if !ok || pfOut == nil {
		t.Fatalf("kernel.Run(prompt.preflight) type = %T, want *robot.PreflightOutput", res)
	}
	if pfOut.Success || !pfOut.Strict || pfOut.ErrorCode != "PREFLIGHT_BLOCKED" {
		t.Fatalf("expected strict PREFLIGHT_BLOCKED from map[string]any, got %+v", pfOut)
	}

	// 2. Subprocess execution of ntm --robot-preflight (inline, file, strict block, empty INVALID_FLAG).
	homeDir := t.TempDir()
	configHome := t.TempDir()
	dataHome := t.TempDir()
	projectDir := t.TempDir()

	runRobotSubprocess := func(args ...string) ([]byte, int) {
		t.Helper()
		rawArgs, err := json.Marshal(args)
		if err != nil {
			t.Fatalf("marshal args: %v", err)
		}
		cmd := exec.Command(os.Args[0], "-test.run=^TestRobotProcessContractHelper$")
		cmd.Dir = projectDir
		cmd.Env = envWithOverrides(os.Environ(),
			"HOME="+homeDir,
			"XDG_CONFIG_HOME="+configHome,
			"XDG_DATA_HOME="+dataHome,
			"NTM_NO_COLOR=1",
			"NTM_CONFIG=",
			"NTM_ROBOT_FORMAT=json",
			"NTM_OUTPUT_FORMAT=",
			"TOON_DEFAULT_FORMAT=",
			"NTM_ROBOT_VERBOSITY=",
			"NTM_ROBOT_CONTRACT_ARGS="+string(rawArgs),
		)
		var stdout, stderr bytes.Buffer
		cmd.Stdout = &stdout
		cmd.Stderr = &stderr
		runErr := cmd.Run()
		exitCode := 0
		if runErr != nil {
			var exitErr *exec.ExitError
			if !errors.As(runErr, &exitErr) {
				t.Fatalf("run subprocess %v: %v (stderr=%s)", args, runErr, stderr.String())
			}
			exitCode = exitErr.ExitCode()
		}
		return stdout.Bytes(), exitCode
	}

	// Inline benign prompt -> exit 0
	cleanRaw, code := runRobotSubprocess("--robot-preflight=Fix unit tests in auth.go")
	if code != 0 {
		t.Fatalf("--robot-preflight clean exit=%d, out=%s", code, string(cleanRaw))
	}
	var cleanOut robot.PreflightOutput
	if err := json.Unmarshal(cleanRaw, &cleanOut); err != nil {
		t.Fatalf("decode clean --robot-preflight: %v (raw=%s)", err, string(cleanRaw))
	}
	if !cleanOut.Success || cleanOut.SchemaID != "ntm:robot:preflight:v1" || cleanOut.Findings == nil {
		t.Fatalf("unexpected clean --robot-preflight output: %+v", cleanOut)
	}

	// --preflight-file -> exit 0
	promptFile := filepath.Join(projectDir, "prompt.txt")
	if err := os.WriteFile(promptFile, []byte("Verify session status cleanly"), 0o644); err != nil {
		t.Fatalf("write prompt file: %v", err)
	}
	fileRaw, code := runRobotSubprocess("--robot-preflight", "--preflight-file="+promptFile)
	if code != 0 {
		t.Fatalf("--robot-preflight --preflight-file exit=%d, out=%s", code, string(fileRaw))
	}
	var fileOut robot.PreflightOutput
	if err := json.Unmarshal(fileRaw, &fileOut); err != nil || !fileOut.Success {
		t.Fatalf("unexpected --preflight-file output: err=%v out=%+v", err, fileOut)
	}

	// --preflight-strict with destructive command -> exit 1 + PREFLIGHT_BLOCKED
	strictRaw, code := runRobotSubprocess("--robot-preflight=rm -rf /tmp/build_cache", "--preflight-strict")
	if code == 0 {
		t.Fatalf("--robot-preflight --preflight-strict should exit non-zero on blocked prompt: %s", string(strictRaw))
	}
	var strictOut robot.PreflightOutput
	if err := json.Unmarshal(strictRaw, &strictOut); err != nil {
		t.Fatalf("decode strict --robot-preflight: %v (raw=%s)", err, string(strictRaw))
	}
	if strictOut.Success || strictOut.ErrorCode != "PREFLIGHT_BLOCKED" || !strictOut.Strict {
		t.Fatalf("unexpected strict --robot-preflight output: %+v", strictOut)
	}

	// Empty prompt -> exit 1 + INVALID_FLAG
	emptyRaw, code := runRobotSubprocess("--robot-preflight=")
	if code == 0 {
		t.Fatalf("--robot-preflight='' should exit non-zero: %s", string(emptyRaw))
	}
	var emptyOut robot.PreflightOutput
	if err := json.Unmarshal(emptyRaw, &emptyOut); err != nil {
		t.Fatalf("decode empty --robot-preflight: %v (raw=%s)", err, string(emptyRaw))
	}
	if emptyOut.Success || emptyOut.ErrorCode != robot.ErrCodeInvalidFlag || emptyOut.Findings == nil {
		t.Fatalf("unexpected empty --robot-preflight output: %+v", emptyOut)
	}
}

func TestReadBoundedPromptReaderAndPreflightStdinCap(t *testing.T) {
	t.Parallel()

	got, err := readBoundedPromptReader(strings.NewReader("hello"), "stdin", 5)
	if err != nil || string(got) != "hello" {
		t.Fatalf("exact-limit read = (%q, %v), want (hello, nil)", string(got), err)
	}
	if _, err := readBoundedPromptReader(strings.NewReader("hello!"), "stdin", 5); err == nil || !strings.Contains(err.Error(), "too large") {
		t.Fatalf("oversized read err = %v, want too large error", err)
	}
	if _, err := readPromptFileOrStdin(t.TempDir()); err == nil || !strings.Contains(err.Error(), "directory") {
		t.Fatalf("directory prompt path err = %v, want directory error", err)
	}

	// Verify ntm preflight - enforces the 10MB stdin cap cleanly without OOM.
	cmd := newPreflightCmd()
	cmd.SetIn(strings.NewReader(strings.Repeat("a", maxPromptInputBytes+1)))
	cmd.SetArgs([]string{"-"})
	err = cmd.Execute()
	if err == nil || !strings.Contains(err.Error(), "too large") {
		t.Fatalf("preflight oversized stdin err = %v, want too large error", err)
	}
}
