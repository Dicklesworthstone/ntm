package resilience

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"time"
	"unicode"

	agentpkg "github.com/Dicklesworthstone/ntm/internal/agent"
	"github.com/Dicklesworthstone/ntm/internal/config"
	"github.com/Dicklesworthstone/ntm/internal/swarm"
	"github.com/Dicklesworthstone/ntm/internal/tmux"
)

const (
	caamLaunchBinding = "caam"
	caamProfileEnv    = "SHALLOW_PROFILE"
)

// ErrCAAMClaudeIsolationConflict refuses two independent credential owners.
// Host-provisioned Claude isolation assignments would override the account
// selected by the surrounding CAAM launch and make its binding inaccurate.
var ErrCAAMClaudeIsolationConflict = errors.New("CAAM account binding cannot be combined with agents.claude_isolate_credentials: isolated Claude credentials can override the selected account")

// LaunchAffinity reports whether a relaunch is bound to the same provider
// profile selected at creation time. Unknown is the explicit compatibility
// state for manifests created before launch bindings existed.
type LaunchAffinity string

const (
	LaunchAffinityPreserved LaunchAffinity = "preserved"
	LaunchAffinityUnknown   LaunchAffinity = "unknown"
)

// LaunchBinding is the only creation-time account-affinity state NTM persists.
// Identifier is an opaque, provider-scoped launcher profile name. It is not a
// home directory, token, credential, or arbitrary pane environment.
type LaunchBinding struct {
	Provider   string `json:"provider"`
	Launcher   string `json:"launcher"`
	Identifier string `json:"identifier"`
}

// CloneLaunchBinding returns an independent copy suitable for long-lived
// monitor state.
func CloneLaunchBinding(binding *LaunchBinding) *LaunchBinding {
	if binding == nil {
		return nil
	}
	cloned := *binding
	return &cloned
}

// CaptureLaunchBinding captures only CAAM's documented, non-secret profile
// identity. No other environment variable is inspected or persisted.
func CaptureLaunchBinding(provider string) *LaunchBinding {
	identifier := strings.TrimSpace(os.Getenv(caamProfileEnv))
	if identifier == "" {
		return nil
	}
	return &LaunchBinding{
		Provider:   canonicalLaunchProvider(provider),
		Launcher:   caamLaunchBinding,
		Identifier: identifier,
	}
}

func canonicalLaunchProvider(provider string) string {
	return string(agentpkg.AgentType(provider).Canonical())
}

// CAAM's provider names differ from NTM's short metadata aliases. Keep the
// stored binding unchanged and translate only at the launcher boundary.
func caamLaunchProvider(provider string) string {
	switch kind := agentpkg.AgentType(provider).Canonical(); kind {
	case agentpkg.AgentTypeClaudeCode:
		return "claude"
	case agentpkg.AgentTypeCodex:
		return "codex"
	case agentpkg.AgentTypeGemini:
		return "gemini"
	default:
		return string(kind)
	}
}

func (binding *LaunchBinding) displayName() string {
	if binding == nil {
		return "unknown"
	}
	return fmt.Sprintf("%s:%s/%s", binding.Launcher, binding.Provider, binding.Identifier)
}

func validateLaunchBinding(provider string, binding *LaunchBinding) error {
	if binding == nil {
		return nil
	}
	if strings.TrimSpace(binding.Launcher) != caamLaunchBinding {
		return fmt.Errorf("unsupported launch binding %s", binding.displayName())
	}
	if strings.TrimSpace(binding.Provider) == "" {
		return fmt.Errorf("launch binding %s has no provider", binding.displayName())
	}
	if strings.TrimSpace(binding.Identifier) == "" {
		return fmt.Errorf("launch binding %s has no identifier", binding.displayName())
	}
	for _, value := range []string{binding.Provider, binding.Identifier} {
		if strings.HasPrefix(strings.TrimSpace(value), "-") {
			return fmt.Errorf("launch binding %s contains leading dash", binding.displayName())
		}
		for _, r := range value {
			if unicode.IsControl(r) {
				return fmt.Errorf("launch binding %s contains control characters", binding.displayName())
			}
		}
	}
	expected := canonicalLaunchProvider(provider)
	actual := canonicalLaunchProvider(binding.Provider)
	if expected == "" || expected == string(agentpkg.AgentTypeUnknown) {
		return fmt.Errorf("cannot resolve launch binding %s for unknown provider %q", binding.displayName(), provider)
	}
	if actual != expected {
		return fmt.Errorf("launch binding %s is scoped to provider %q, not %q", binding.displayName(), actual, expected)
	}
	return nil
}

type launchBindingPreflight func(context.Context, string, *LaunchBinding) error

func caamBinaryPath(configured string) string {
	if binary := strings.TrimSpace(configured); binary != "" {
		return binary
	}
	return caamLaunchBinding
}

func preflightCAAMLaunchBinding(ctx context.Context, binary string, binding *LaunchBinding) error {
	// A profile name can be recreated for another provider. CAAM checks
	// --tool against its live profile metadata before printing or launching.
	cmd := exec.CommandContext(ctx, binary, "shallow-spawn", "--tool", caamLaunchProvider(binding.Provider), binding.Identifier, "--print-env")
	cmd.Stdout = io.Discard
	cmd.Stderr = io.Discard
	return cmd.Run()
}

// PrepareLaunchCommand resolves a persisted launch binding before returning a
// command that re-enters that profile. A nil binding preserves legacy launch
// behavior while explicitly reporting unknown affinity.
func PrepareLaunchCommand(
	ctx context.Context,
	provider string,
	configuredCAAMBinary string,
	binding *LaunchBinding,
	command string,
) (string, LaunchAffinity, error) {
	return prepareLaunchCommand(ctx, provider, configuredCAAMBinary, binding, command, preflightCAAMLaunchBinding)
}

func prepareLaunchCommand(
	ctx context.Context,
	provider string,
	configuredCAAMBinary string,
	binding *LaunchBinding,
	command string,
	preflight launchBindingPreflight,
) (string, LaunchAffinity, error) {
	if binding == nil {
		return command, LaunchAffinityUnknown, nil
	}
	if ctx == nil {
		return "", "", errors.New("launch binding preflight requires a context")
	}
	if err := ctx.Err(); err != nil {
		return "", "", err
	}
	if err := validateLaunchBinding(provider, binding); err != nil {
		return "", "", err
	}
	binary := caamBinaryPath(configuredCAAMBinary)
	if err := preflight(ctx, binary, binding); err != nil {
		return "", "", fmt.Errorf("resolve launch binding %s: %w", binding.displayName(), err)
	}
	// caam exec()s the argv after "--" directly, without a shell, but the
	// agent command is a shell string: templates carry env assignments
	// (CODEX_SYSTEM_PROMPT="$(cat …)" codex …, GEMINI_SYSTEM_MD=… gemini),
	// launch prefixes such as systemd-run, and operators write `a && b`. Hand
	// the whole string to one shell running under the profile so every part
	// of it inherits the profile's HOME. Passing it bare would either fail to
	// exec an env assignment or, worse, run the part after `&&` OUTSIDE the
	// profile while the restart reported the affinity as preserved.
	return wrapLaunchBindingCommand(binary, binding, "sh", command), LaunchAffinityPreserved, nil
}

func wrapLaunchBindingCommand(binary string, binding *LaunchBinding, shell, command string) string {
	if binding == nil {
		return command
	}
	// Repeat the provider constraint at execution: preflight cannot authorize
	// a profile whose provider changes before the saved command is launched.
	return tmux.ShellQuote(binary) + " shallow-spawn --tool " + tmux.ShellQuote(caamLaunchProvider(binding.Provider)) + " " + tmux.ShellQuote(binding.Identifier) +
		" -- " + shell + " -c " + tmux.ShellQuote(tmux.ForegroundShellCommand(command))
}

// BindLaunchCommand renders a validated account-bound command without running
// a subprocess. Fresh launches already resolved their profile from CAAM's
// ranked pool; replay uses PrepareLaunchCommand to revalidate a saved binding.
// The launcher repeats the provider constraint before executing the command,
// so a removed or reassigned profile cannot fall through to host credentials.
// Persist the inner command and binding separately, never this wrapper.
func BindLaunchCommand(provider, configuredCAAMBinary string, binding *LaunchBinding, command string) (string, error) {
	if err := validateLaunchBinding(provider, binding); err != nil {
		return "", err
	}
	return wrapLaunchBindingCommand(caamBinaryPath(configuredCAAMBinary), binding, "/bin/sh", command), nil
}

// AgentLaunchPlan holds a validated snapshot of a pane's durable launch inputs.
// Preflight performs no filesystem provisioning, so callers can validate an
// entire checkpoint before replacing a session or while reporting a dry run.
type AgentLaunchPlan struct {
	spec       tmux.AgentLaunchSpec
	command    string
	cfg        *config.Config
	binding    *LaunchBinding
	caamBinary string
}

// PreflightAgentLaunchSpec checks that saved launch settings can be replayed.
// Explicit environment values are never recovered from ambient process state:
// their omission is an error even if a variable with the same name exists now.
func PreflightAgentLaunchSpec(ctx context.Context, cfg *config.Config, spec tmux.AgentLaunchSpec, projectDir string) (*AgentLaunchPlan, error) {
	return preflightAgentLaunchSpec(ctx, cfg, spec, projectDir, swarm.CheckClaudeCredentialIsolation)
}

func preflightAgentLaunchSpec(ctx context.Context, cfg *config.Config, spec tmux.AgentLaunchSpec, projectDir string, checkIsolation func() error) (*AgentLaunchPlan, error) {
	if ctx == nil {
		return nil, errors.New("agent launch preflight requires a context")
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if err := spec.ValidateReplay(spec.AgentType); err != nil {
		return nil, err
	}
	if spec.CAAMProfile != "" && spec.ClaudeIsolateCredentials {
		return nil, ErrCAAMClaudeIsolationConflict
	}
	// The directory is part of the eventual pane input too. Validate the
	// assembled command during read-only preflight so a dry run cannot accept
	// a launch that would be rejected only after its pane has been replaced.
	if _, err := tmux.BuildPaneCommand(projectDir, spec.Command); err != nil {
		return nil, fmt.Errorf("preflight agent launch command: %w", err)
	}
	if err := verifyAgentSystemPrompt(spec); err != nil {
		return nil, err
	}
	command, err := config.PinPersonaPromptReader(spec.Command, string(spec.AgentType), spec.SystemPromptFile)
	if err != nil {
		return nil, fmt.Errorf("preflight saved persona reader: %w", err)
	}
	if spec.ClaudeIsolateCredentials {
		if err := checkIsolation(); err != nil {
			return nil, fmt.Errorf("preflight saved Claude credential isolation: %w", err)
		}
	}
	plan := &AgentLaunchPlan{spec: spec, command: command}
	plan.spec.OmittedEnv = append([]string(nil), spec.OmittedEnv...)
	if cfg == nil && (spec.ClaudeIsolateCredentials || spec.CAAMProfile != "") {
		var err error
		cfg, err = config.LoadMergedStrict(projectDir, "")
		if err != nil {
			return nil, fmt.Errorf("loading agent replay configuration: %w", err)
		}
	}
	if cfg != nil {
		copy := *cfg
		plan.cfg = &copy
		plan.caamBinary = cfg.Integrations.CAAM.BinaryPath
	}
	if spec.ClaudeIsolateCredentials {
		// Resolve only the saved file reference, not a new default from the
		// current configuration. The helper checks usability without exposing
		// its contents in the generated command or diagnostic messages.
		tokenFile, err := swarm.ResolveClaudeSetupTokenFile(spec.ClaudeTokenFile)
		if err != nil {
			return nil, fmt.Errorf("preflight saved Claude token file: %w", err)
		}
		plan.cfg.Agents.ClaudeIsolateCredentials = true
		plan.cfg.Agents.ClaudeTokenFile = tokenFile
	}
	if spec.CAAMProfile != "" {
		plan.binding = &LaunchBinding{
			Provider: string(spec.AgentType.Canonical()), Launcher: caamLaunchBinding, Identifier: spec.CAAMProfile,
		}
		// Pin the executable that passes preflight: an explicit recovery PATH
		// must not select another caam or shell after the pane is respawned.
		binary, err := exec.LookPath(caamBinaryPath(plan.caamBinary))
		if err != nil {
			return nil, fmt.Errorf("resolve saved CAAM executable: %w", err)
		}
		plan.caamBinary, err = filepath.Abs(binary)
		if err != nil {
			return nil, errors.New("cannot resolve absolute saved CAAM executable")
		}
		shell, err := os.Stat("/bin/sh")
		if err != nil || !shell.Mode().IsRegular() || shell.Mode().Perm()&0111 == 0 {
			return nil, errors.New("saved CAAM replay requires an executable /bin/sh")
		}
		preflightCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
		_, _, err = PrepareLaunchCommand(preflightCtx, string(spec.AgentType), plan.caamBinary, plan.binding, plan.command)
		cancel()
		if err != nil {
			return nil, err
		}
	}
	return plan, ctx.Err()
}

func verifyAgentSystemPrompt(spec tmux.AgentLaunchSpec) error {
	if spec.SystemPromptFile == "" {
		return nil
	}
	info, err := os.Stat(spec.SystemPromptFile)
	if err != nil {
		return fmt.Errorf("inspect saved system prompt %s: %w", spec.SystemPromptFile, err)
	}
	if !info.Mode().IsRegular() {
		return fmt.Errorf("saved system prompt %s is not a regular file", spec.SystemPromptFile)
	}
	f, err := os.Open(spec.SystemPromptFile)
	if err != nil {
		return fmt.Errorf("open saved system prompt %s: %w", spec.SystemPromptFile, err)
	}
	defer f.Close()
	info, err = f.Stat()
	if err != nil || !info.Mode().IsRegular() {
		return fmt.Errorf("saved system prompt %s is not a readable regular file", spec.SystemPromptFile)
	}
	// Prepared persona prompts are small text artifacts. Bound the read even
	// when a saved path has been replaced, without ever including its contents
	// in diagnostics or regenerating it from a changed persona registry.
	const maxPromptBytes = 1 << 20
	hash := sha256.New()
	n, err := io.Copy(hash, io.LimitReader(f, maxPromptBytes+1))
	if err != nil {
		return fmt.Errorf("read saved system prompt %s: %w", spec.SystemPromptFile, err)
	}
	if n > maxPromptBytes {
		return fmt.Errorf("saved system prompt %s exceeds 1 MiB", spec.SystemPromptFile)
	}
	if !strings.EqualFold(hex.EncodeToString(hash.Sum(nil)), spec.SystemPromptSHA256) {
		return fmt.Errorf("saved system prompt %s changed since the agent was launched", spec.SystemPromptFile)
	}
	return nil
}

// Prepare provisions destination-specific isolation after preflight has passed.
// It returns the launch command without a working-directory prefix. Callers keep
// the original specification on the pane; persisting this prepared command
// would nest account wrappers and reuse a predecessor's private configuration.
func (plan *AgentLaunchPlan) Prepare(ctx context.Context, projectDir, session string, paneIndex int) (string, error) {
	return plan.prepareForKey(ctx, projectDir, session, paneIndex, strconv.Itoa(paneIndex), true)
}

// Preview renders the same launch text as Prepare without provisioning private
// configuration. Recovery uses it to validate the complete command and select
// its transport before replacing a pane, including during a dry run.
func (plan *AgentLaunchPlan) Preview(ctx context.Context, projectDir, session string, paneIndex int) (string, error) {
	return plan.prepareForKey(ctx, projectDir, session, paneIndex, strconv.Itoa(paneIndex), false)
}

// PrepareInPlace provisions isolation for restarting the same physical pane in
// place, preserving any persisted ClaudeIsolationKey (e.g. "controller" or a
// multi-window logical slot) so windows sharing pane index 0 do not collide.
func (plan *AgentLaunchPlan) PrepareInPlace(ctx context.Context, projectDir, session string, paneIndex int) (string, error) {
	return plan.prepareForKey(ctx, projectDir, session, paneIndex, plan.inPlaceIsolationKey(paneIndex), true)
}

// PreviewInPlace renders the same in-place restart command as PrepareInPlace
// without provisioning private configuration.
func (plan *AgentLaunchPlan) PreviewInPlace(ctx context.Context, projectDir, session string, paneIndex int) (string, error) {
	return plan.prepareForKey(ctx, projectDir, session, paneIndex, plan.inPlaceIsolationKey(paneIndex), false)
}

func (plan *AgentLaunchPlan) inPlaceIsolationKey(paneIndex int) string {
	if plan != nil {
		if key := strings.TrimSpace(plan.spec.ClaudeIsolationKey); key != "" {
			return key
		}
	}
	return strconv.Itoa(paneIndex)
}

func (plan *AgentLaunchPlan) prepareForKey(ctx context.Context, projectDir, session string, paneIndex int, isolationKey string, provision bool) (string, error) {
	if plan == nil {
		return "", errors.New("agent launch plan is required")
	}
	if ctx == nil {
		return "", errors.New("agent launch preparation requires a context")
	}
	if err := ctx.Err(); err != nil {
		return "", err
	}
	if err := tmux.ValidateSessionName(session); err != nil {
		return "", fmt.Errorf("agent launch destination: %w", err)
	}
	if paneIndex < 0 {
		return "", errors.New("agent launch pane index must be non-negative")
	}
	if err := verifyAgentSystemPrompt(plan.spec); err != nil {
		return "", err
	}
	command := plan.command
	if plan.spec.ClaudeIsolateCredentials {
		key := strings.TrimSpace(isolationKey)
		if key == "" {
			key = strconv.Itoa(paneIndex)
		}
		env := swarm.NewClaudeConfigProvisioner(projectDir).EnvForPane(session, key, plan.cfg.Agents.ClaudeTokenFile)
		if provision {
			var err error
			env, err = swarm.ProvisionClaudeIsolationForKey(plan.cfg, projectDir, session, key)
			if err != nil {
				return "", fmt.Errorf("provisioning saved Claude credential isolation: %w", err)
			}
		}
		command = env.ApplyToCommand(command)
	}
	if plan.spec.AgentMailProject != "" {
		command = "AGENT_MAIL_PROJECT=" + tmux.ShellQuote(plan.spec.AgentMailProject) + " " + command
	}
	if err := ctx.Err(); err != nil {
		return "", err
	}
	return wrapLaunchBindingCommand(plan.caamBinary, plan.binding, "/bin/sh", command), nil
}

// PrepareAgentLaunchSpec is the shared replay path for operations that do not
// need to separate read-only preflight from destination provisioning.
func PrepareAgentLaunchSpec(ctx context.Context, cfg *config.Config, spec tmux.AgentLaunchSpec, projectDir, session string, paneIndex int) (string, error) {
	plan, err := PreflightAgentLaunchSpec(ctx, cfg, spec, projectDir)
	if err != nil {
		return "", err
	}
	return plan.Prepare(ctx, projectDir, session, paneIndex)
}

// PrepareAgentLaunchSpecInPlace is the shared in-place restart path for
// reviving an existing pane in its original session while preserving any
// persisted ClaudeIsolationKey (such as "controller" or a multi-window slot).
func PrepareAgentLaunchSpecInPlace(ctx context.Context, cfg *config.Config, spec tmux.AgentLaunchSpec, projectDir, session string, paneIndex int) (string, error) {
	plan, err := PreflightAgentLaunchSpec(ctx, cfg, spec, projectDir)
	if err != nil {
		return "", err
	}
	return plan.PrepareInPlace(ctx, projectDir, session, paneIndex)
}
