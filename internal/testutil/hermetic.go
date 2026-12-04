// Package testutil provides hermetic test environment isolation helpers shared
// across unit and end-to-end suites (GH #341).
package testutil

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Dicklesworthstone/ntm/internal/process"
)

var (
	goEnvOnce     sync.Once
	cachedGoCache string
	cachedModDir  string
)

func resolveHostGoCaches() (goCache, goModCache string) {
	goEnvOnce.Do(func() {
		cachedGoCache = strings.TrimSpace(os.Getenv("GOCACHE"))
		cachedModDir = strings.TrimSpace(os.Getenv("GOMODCACHE"))
		if cachedGoCache != "" && cachedModDir != "" {
			return
		}
		out, err := exec.Command("go", "env", "GOCACHE", "GOMODCACHE").Output()
		if err != nil {
			return
		}
		lines := strings.Split(strings.TrimSpace(string(out)), "\n")
		if cachedGoCache == "" && len(lines) >= 1 {
			cachedGoCache = strings.TrimSpace(lines[0])
		}
		if cachedModDir == "" && len(lines) >= 2 {
			cachedModDir = strings.TrimSpace(lines[1])
		}
	})
	return cachedGoCache, cachedModDir
}

// HermeticSandbox describes the isolated directory layout and scrubbed ambient
// environment variables applied to a test via NewHermeticSandbox / HermeticEnv.
type HermeticSandbox struct {
	Root          string   `json:"root"`
	HomeDir       string   `json:"home_dir"`
	ConfigHome    string   `json:"xdg_config_home"`
	DataHome      string   `json:"xdg_data_home"`
	StateHome     string   `json:"xdg_state_home"`
	CacheHome     string   `json:"xdg_cache_home"`
	ScrubbedKeys  []string `json:"scrubbed_keys"`
	PreservedKeys []string `json:"preserved_keys,omitempty"`
}

type hermeticConfig struct {
	preservePrefixes []string
	preserveKeys     map[string]bool
}

// HermeticOption customizes HermeticEnv / NewHermeticSandbox behavior.
type HermeticOption func(*hermeticConfig)

// WithPreservePrefixes retains matching environment variables (for example
// "NTM_E2E_" harness configuration knobs) that would otherwise be scrubbed.
func WithPreservePrefixes(prefixes ...string) HermeticOption {
	return func(cfg *hermeticConfig) {
		for _, p := range prefixes {
			if p != "" {
				cfg.preservePrefixes = append(cfg.preservePrefixes, p)
			}
		}
	}
}

// WithPreserveKeys retains specific environment variables (for example
// "NTM_TMUX_BINARY" when a test process pre-configured an isolated binary).
func WithPreserveKeys(keys ...string) HermeticOption {
	return func(cfg *hermeticConfig) {
		if cfg.preserveKeys == nil {
			cfg.preserveKeys = make(map[string]bool, len(keys))
		}
		for _, k := range keys {
			if k != "" {
				cfg.preserveKeys[k] = true
			}
		}
	}
}

// HermeticEnv scrubs ambient AGENT_MAIL_*, TMUX, TMUX_PANE, NTM_*, BEADS_DB,
// and BD_* environment variables via t.Setenv, points AGENT_MAIL_URL at
// ClosedAgentMailURL (unless preserved), isolates HOME and XDG_* directories
// inside t.TempDir(), and registers a failure diagnostic summary via
// t.Cleanup. It returns the sandbox root path.
func HermeticEnv(t testing.TB, opts ...HermeticOption) string {
	t.Helper()
	return NewHermeticSandbox(t, opts...).Root
}

// NewHermeticSandbox creates a hermetic environment sandbox for t and returns
// its resolved directory and environment metadata.
func NewHermeticSandbox(t testing.TB, opts ...HermeticOption) HermeticSandbox {
	t.Helper()

	cfg := hermeticConfig{
		preserveKeys: make(map[string]bool),
	}
	for _, opt := range opts {
		if opt != nil {
			opt(&cfg)
		}
	}

	// Pin Go build/module caches before isolating HOME and XDG_CACHE_HOME so any
	// child `go build` / `go test` invocations do not suffer cold-cache rebuilds.
	goCache, goModCache := resolveHostGoCaches()
	if goCache != "" {
		t.Setenv("GOCACHE", goCache)
	}
	if goModCache != "" {
		t.Setenv("GOMODCACHE", goModCache)
	}

	isPreserved := func(key string) bool {
		if cfg.preserveKeys[key] {
			return true
		}
		for _, prefix := range cfg.preservePrefixes {
			if strings.HasPrefix(key, prefix) {
				return true
			}
		}
		return false
	}

	shouldScrub := func(key string) bool {
		switch key {
		case "TMUX", "TMUX_PANE", "BEADS_DB":
			return true
		case "TMUX_TMPDIR":
			// Preserve isolated tmux server socket roots established by TestMain.
			return false
		}
		return strings.HasPrefix(key, "AGENT_MAIL_") ||
			strings.HasPrefix(key, "NTM_") ||
			strings.HasPrefix(key, "BD_")
	}

	scrubSet := map[string]bool{
		"TMUX":      true,
		"TMUX_PANE": true,
		"BEADS_DB":  true,
	}
	preservedSet := make(map[string]bool)

	for _, entry := range os.Environ() {
		key, _, _ := strings.Cut(entry, "=")
		if key == "" || !shouldScrub(key) {
			continue
		}
		if isPreserved(key) {
			delete(scrubSet, key)
			preservedSet[key] = true
			continue
		}
		scrubSet[key] = true
	}

	for key := range scrubSet {
		if isPreserved(key) {
			delete(scrubSet, key)
			preservedSet[key] = true
		}
	}

	scrubbedKeys := make([]string, 0, len(scrubSet))
	for key := range scrubSet {
		scrubbedKeys = append(scrubbedKeys, key)
	}
	sort.Strings(scrubbedKeys)
	for _, key := range scrubbedKeys {
		t.Setenv(key, "")
	}
	// An empty AGENT_MAIL_URL makes ntm fall back to the default local server,
	// so point it at a port that refuses connections instead.
	if !isPreserved("AGENT_MAIL_URL") {
		t.Setenv("AGENT_MAIL_URL", ClosedAgentMailURL)
	}

	preservedKeys := make([]string, 0, len(preservedSet))
	for key := range preservedSet {
		preservedKeys = append(preservedKeys, key)
	}
	sort.Strings(preservedKeys)

	root := t.TempDir()
	sandbox := HermeticSandbox{
		Root:          root,
		HomeDir:       filepath.Join(root, "home"),
		ConfigHome:    filepath.Join(root, "xdg-config"),
		DataHome:      filepath.Join(root, "xdg-data"),
		StateHome:     filepath.Join(root, "xdg-state"),
		CacheHome:     filepath.Join(root, "xdg-cache"),
		ScrubbedKeys:  scrubbedKeys,
		PreservedKeys: preservedKeys,
	}

	for _, dir := range []string{
		sandbox.HomeDir,
		sandbox.ConfigHome,
		sandbox.DataHome,
		sandbox.StateHome,
		sandbox.CacheHome,
	} {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatalf("hermetic env mkdir %s: %v", dir, err)
		}
	}

	t.Setenv("HOME", sandbox.HomeDir)
	t.Setenv("XDG_CONFIG_HOME", sandbox.ConfigHome)
	t.Setenv("XDG_DATA_HOME", sandbox.DataHome)
	t.Setenv("XDG_STATE_HOME", sandbox.StateHome)
	t.Setenv("XDG_CACHE_HOME", sandbox.CacheHome)

	t.Cleanup(func() {
		if !t.Failed() {
			return
		}
		diag := struct {
			Test          string         `json:"test"`
			Root          string         `json:"root"`
			HomeDir       string         `json:"home_dir"`
			ConfigHome    string         `json:"xdg_config_home"`
			DataHome      string         `json:"xdg_data_home"`
			StateHome     string         `json:"xdg_state_home"`
			CacheHome     string         `json:"xdg_cache_home"`
			TmuxTmpDir    string         `json:"tmux_tmpdir,omitempty"`
			ScrubbedKeys  []string       `json:"scrubbed_keys"`
			PreservedKeys []string       `json:"preserved_keys,omitempty"`
			EntryCounts   map[string]int `json:"entry_counts"`
		}{
			Test:          t.Name(),
			Root:          sandbox.Root,
			HomeDir:       sandbox.HomeDir,
			ConfigHome:    sandbox.ConfigHome,
			DataHome:      sandbox.DataHome,
			StateHome:     sandbox.StateHome,
			CacheHome:     sandbox.CacheHome,
			TmuxTmpDir:    os.Getenv("TMUX_TMPDIR"),
			ScrubbedKeys:  sandbox.ScrubbedKeys,
			PreservedKeys: sandbox.PreservedKeys,
			EntryCounts: map[string]int{
				"home":       countDirEntries(sandbox.HomeDir),
				"xdg_config": countDirEntries(sandbox.ConfigHome),
				"xdg_data":   countDirEntries(sandbox.DataHome),
				"xdg_state":  countDirEntries(sandbox.StateHome),
				"xdg_cache":  countDirEntries(sandbox.CacheHome),
			},
		}
		if raw, err := json.Marshal(diag); err == nil {
			t.Logf("[HERMETIC-DIAG] %s", raw)
		}
	})

	return sandbox
}

func countDirEntries(dir string) int {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return -1
	}
	return len(entries)
}

// ForegroundShellFixture exercises generated launch programs in a real
// controlling terminal without a tmux server. Linux /proc supplies the same
// foreground-process-group evidence used by tmux's pane_current_command.
type ForegroundShellFixture struct {
	Command             string
	WorkDir             string
	ExpectedEnvironment map[string]string

	t          *testing.T
	ctx        context.Context
	script     string
	sleep      string
	wrapperPID string
	status     string
	cmd        *exec.Cmd
	input      io.WriteCloser
	output     bytes.Buffer
	waited     bool
}

// ForegroundShellEvidence records the executable visible while the provider
// runs and the shell visible after its exit, plus the completed terminal log.
type ForegroundShellEvidence struct {
	ProviderCommand string
	ShellCommand    string
	Output          string
}

func NewForegroundShellFixture(t *testing.T) *ForegroundShellFixture {
	t.Helper()
	if runtime.GOOS != "linux" {
		t.Skip("foreground launch fixture requires Linux procfs and util-linux script")
	}
	script, err := exec.LookPath("script")
	if err != nil {
		t.Skip("foreground launch fixture requires util-linux script")
	}
	sleep, err := exec.LookPath("sleep")
	if err != nil {
		t.Fatal("foreground launch fixture requires sleep")
	}
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	dir := t.TempDir()
	f := &ForegroundShellFixture{
		t: t, ctx: ctx, script: script, sleep: sleep, WorkDir: dir,
		wrapperPID: filepath.Join(dir, "wrapper-pid"), status: filepath.Join(dir, "provider-status"),
		ExpectedEnvironment: map[string]string{"NTM_FOREGROUND_TEST_VALUE": "literal value 'quoted'"},
	}
	quote := func(s string) string { return "'" + strings.ReplaceAll(s, "'", "'\\''") + "'" }
	// sleep is a real non-shell provider stand-in. The trailing read keeps
	// the wrapper alive after provider exit so terminal restoration is an
	// observable state, rather than a race against shell termination.
	f.Command = "printf '%s' \"$$\" > " + quote(f.wrapperPID) + "; cd " + quote(dir) +
		" && NTM_FOREGROUND_TEST_VALUE=" + quote(f.ExpectedEnvironment["NTM_FOREGROUND_TEST_VALUE"]) + " " + quote(sleep) + " 30; " +
		"ntm_provider_status=$?; printf '%s' \"$ntm_provider_status\" > " + quote(f.status) +
		"; read -r ntm_fixture_release; exit \"$ntm_provider_status\""
	t.Cleanup(func() {
		if data, err := os.ReadFile(f.wrapperPID); !f.waited && err == nil {
			if pid, err := strconv.Atoi(string(data)); err == nil {
				for _, childPID := range process.GetChildPIDs(pid, 8) {
					if child, err := os.FindProcess(childPID); err == nil {
						_ = child.Kill()
						_ = child.Release()
					}
				}
			}
		}
		cancel()
		if f.input != nil {
			_ = f.input.Close()
		}
		if f.cmd != nil && f.cmd.Process != nil && !f.waited {
			_ = f.cmd.Process.Kill()
			_ = f.cmd.Wait()
		}
	})
	return f
}

// Start evaluates the caller's exact public launch command in a controlling
// PTY. SHELL pins script's outer parser without changing the generated command.
func (f *ForegroundShellFixture) Start(command string) error {
	if f.cmd != nil {
		return errors.New("foreground fixture already started")
	}
	f.cmd = exec.CommandContext(f.ctx, f.script, "-q", "-e", "-c", command, "/dev/null")
	f.cmd.Env = append(os.Environ(), "SHELL=/bin/sh")
	f.cmd.Dir = f.WorkDir
	f.cmd.Stdout, f.cmd.Stderr = &f.output, &f.output
	f.cmd.WaitDelay = time.Second
	var err error
	f.input, err = f.cmd.StdinPipe()
	if err != nil {
		return err
	}
	return f.cmd.Start()
}

// WaitFile waits for an explicit fixture handshake, bounded by the same
// context as the terminal process; it never treats a timing delay as evidence.
func (f *ForegroundShellFixture) WaitFile(path string) string {
	f.t.Helper()
	for {
		if data, err := os.ReadFile(path); err == nil && len(data) > 0 {
			return string(data)
		}
		select {
		case <-f.ctx.Done():
			f.t.Fatalf("foreground launch did not publish %s: %v", filepath.Base(path), f.ctx.Err())
		case <-time.After(5 * time.Millisecond):
		}
	}
}

// AssertLifecycle verifies provider foreground ownership, original cwd/env,
// shell restoration after a failed provider, compound continuation, and the
// final nonzero exit status. The provider is deliberately killed, not a shell
// script that could accidentally satisfy the wrong foreground contract.
func (f *ForegroundShellFixture) AssertLifecycle() ForegroundShellEvidence {
	f.t.Helper()
	wrapperPID, err := strconv.Atoi(f.WaitFile(f.wrapperPID))
	if err != nil || wrapperPID <= 0 {
		f.t.Fatal("invalid foreground wrapper identity")
	}
	providerPID := 0
	for providerPID == 0 {
		for _, pid := range process.GetChildPIDs(wrapperPID, 8) {
			argv := process.GetCmdline(pid)
			if len(argv) > 0 && argv[0] == f.sleep {
				providerPID = pid
				break
			}
		}
		if providerPID == 0 {
			select {
			case <-f.ctx.Done():
				f.t.Fatal("provider did not start under the launch wrapper")
			case <-time.After(5 * time.Millisecond):
			}
		}
	}
	foreground, group, _, ok := process.SessionTerminalForeground(providerPID)
	if !ok || foreground != providerPID || group != providerPID {
		f.t.Fatalf("provider is hidden behind its shell: pid=%d group=%d foreground=%d observed=%t", providerPID, group, foreground, ok)
	}
	foreground, group, _, ok = process.SessionTerminalForeground(wrapperPID)
	if !ok || foreground != providerPID || group == foreground {
		f.t.Fatal("wrapper did not hand its terminal to the provider")
	}
	cwd, err := os.Readlink(fmt.Sprintf("/proc/%d/cwd", providerPID))
	if err != nil || cwd != f.WorkDir {
		f.t.Fatal("launch changed the provider working directory")
	}
	environment, err := os.ReadFile(fmt.Sprintf("/proc/%d/environ", providerPID))
	if err != nil {
		f.t.Fatal("cannot observe provider environment")
	}
	for name, value := range f.ExpectedEnvironment {
		if !bytes.Contains(append([]byte{0}, environment...), []byte("\x00"+name+"="+value+"\x00")) {
			f.t.Fatalf("launch lost the explicit %s environment value", name)
		}
	}
	provider, err := os.FindProcess(providerPID)
	if err != nil {
		f.t.Fatal(err)
	}
	if err := provider.Kill(); err != nil {
		f.t.Fatal(err)
	}
	_ = provider.Release()
	if status := f.WaitFile(f.status); status != "137" {
		f.t.Fatalf("compound continuation lost provider failure: status=%s", status)
	}
	foreground, group, _, ok = process.SessionTerminalForeground(wrapperPID)
	if !ok || foreground != group || group <= 0 {
		f.t.Fatal("shell did not regain the terminal after provider exit")
	}
	argv := process.GetCmdline(wrapperPID)
	if len(argv) == 0 {
		f.t.Fatal("wrapper disappeared before shell restoration was observed")
	}
	evidence := ForegroundShellEvidence{ProviderCommand: filepath.Base(f.sleep), ShellCommand: filepath.Base(argv[0])}
	if _, err := io.WriteString(f.input, "release\n"); err != nil {
		f.t.Fatal(err)
	}
	_ = f.input.Close()
	err = f.cmd.Wait()
	f.waited = true
	var exit *exec.ExitError
	if !errors.As(err, &exit) || exit.ExitCode() != 137 {
		f.t.Fatalf("launch wrapper changed the provider exit status: %v", err)
	}
	evidence.Output = f.output.String()
	if strings.Contains(evidence.Output, "job control turned off") || strings.Contains(evidence.Output, "can't access tty") {
		f.t.Fatal("launch wrapper could not acquire terminal job control")
	}
	return evidence
}
