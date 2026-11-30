package session

import (
	"context"
	"fmt"
	"net/url"
	"os"
	"os/exec"
	"reflect"
	"strconv"
	"strings"
	"time"

	"github.com/Dicklesworthstone/ntm/internal/agentsession"
	"github.com/Dicklesworthstone/ntm/internal/audit"
	"github.com/Dicklesworthstone/ntm/internal/tmux"
)

const paneSessionBindingTimeout = 1500 * time.Millisecond

type paneBindingDiscoverer interface {
	ObserveBinding(context.Context, string, string, int, time.Time) agentsession.BindingObservation
}

// Capture captures the current state of a tmux session.
func Capture(sessionName string) (state *SessionState, err error) {
	correlationID := audit.NewCorrelationID()
	auditStart := time.Now()
	_ = audit.LogEvent(sessionName, audit.EventTypeCommand, audit.ActorSystem, "session.capture", map[string]interface{}{
		"phase":          "start",
		"session":        sessionName,
		"correlation_id": correlationID,
	}, nil)
	defer func() {
		payload := map[string]interface{}{
			"phase":          "finish",
			"session":        sessionName,
			"success":        err == nil,
			"duration_ms":    time.Since(auditStart).Milliseconds(),
			"correlation_id": correlationID,
		}
		if state != nil {
			payload["panes"] = len(state.Panes)
			payload["agents"] = state.Agents.Total()
			payload["layout"] = state.Layout
			payload["work_dir"] = state.WorkDir
		}
		if err != nil {
			payload["error"] = err.Error()
		}
		_ = audit.LogEvent(sessionName, audit.EventTypeCommand, audit.ActorSystem, "session.capture", payload, nil)
	}()

	session, err := tmux.GetSession(sessionName)
	if err != nil {
		return nil, err
	}

	panes, err := tmux.GetPanes(sessionName)
	if err != nil {
		return nil, err
	}

	// Count agents by type
	agents := countAgents(panes)

	// Detect working directory from active pane, first pane, or process
	cwd := detectWorkDir(sessionName, panes)

	// Map topology immediately, then sample resumable provider bindings in the
	// background while the remaining session metadata is collected.
	paneStates := mapPaneStates(panes, cwd)
	if err := capturePaneLaunchState(context.Background(), paneStates); err != nil {
		return nil, err
	}
	if tmux.DefaultClient.Remote != "" && !savedDirectoryIsAbsolute(cwd) {
		return nil, fmt.Errorf("capturing remote session working directory: no absolute path was observed on the SSH host")
	}
	// Discovery can outlive its deadline while a provider finishes a filesystem
	// read. Keep its inputs separate from the states enriched after that deadline.
	paneWorkDirs := make(map[string]string, len(paneStates))
	for _, pane := range paneStates {
		paneWorkDirs[pane.PaneID] = pane.WorkDir
	}
	bindingObservedAt := time.Now().UTC()
	bindingCtx, cancelBindings := context.WithTimeout(context.Background(), paneSessionBindingTimeout)
	defer cancelBindings()
	bindingResults := make(chan []agentsession.BindingObservation, 1)
	if tmux.DefaultClient.Remote != "" {
		// Remote tmux PIDs and paths belong to another host. Local provider
		// discovery can otherwise turn an unrelated PID or transcript with the
		// same path into a seemingly fresh, resumable remote conversation.
		bindings := make([]agentsession.BindingObservation, len(panes))
		for i, pane := range panes {
			if agentsession.ResumeProvider(string(pane.Type)) != "" {
				bindings[i] = unavailablePaneSessionBinding(string(pane.Type), bindingObservedAt, nil)
				bindings[i].FailureCode = "remote_host"
			}
		}
		bindingResults <- bindings
	} else if hasResumablePane(panes) {
		go func() {
			bindingResults <- samplePaneSessionBindings(
				bindingCtx,
				panes,
				cwd,
				bindingObservedAt,
				agentsession.NewDiscoverer(),
				func(_ context.Context, paneID string) string {
					if directory := paneWorkDirs[paneID]; directory != "" {
						return directory
					}
					return cwd
				},
			)
		}()
	} else {
		bindingResults <- make([]agentsession.BindingObservation, len(panes))
	}

	// Local git metadata is not evidence about a same-named remote directory.
	var gitBranch, gitRemote, gitCommit string
	if tmux.DefaultClient.Remote == "" {
		gitBranch, gitRemote, gitCommit = getGitInfo(cwd)
	}

	// Get layout (whole-session fallback) and per-window fidelity metadata.
	layout := getLayout(sessionName)
	windows := captureWindows(sessionName)
	bindings := awaitPaneSessionBindings(bindingCtx, bindingResults, panes, bindingObservedAt)
	applyPaneSessionBindings(paneStates, bindings)
	if err := verifyCapturedPanes(context.Background(), sessionName, panes, paneStates); err != nil {
		return nil, err
	}

	// Parse session creation time (tmux format varies, try common formats)
	var createdAt time.Time
	if session.Created != "" {
		// Try parsing various tmux date formats
		formats := []string{
			"Mon Jan 2 15:04:05 2006",
			"Mon Jan _2 15:04:05 2006",
			time.UnixDate,
			time.ANSIC,
		}
		for _, format := range formats {
			if t, err := time.Parse(format, session.Created); err == nil {
				createdAt = t.UTC()
				break
			}
		}
	}

	state = &SessionState{
		Name:       sessionName,
		SavedAt:    time.Now().UTC(),
		RemoteHost: tmux.DefaultClient.Remote,
		WorkDir:    cwd,
		GitBranch:  gitBranch,
		GitRemote:  gitRemote,
		GitCommit:  gitCommit,
		Agents:     agents,
		Panes:      paneStates,
		Layout:     layout,
		Windows:    windows,
		CreatedAt:  createdAt,
		Version:    StateVersion,
	}

	return state, nil
}

// captureWindows records per-window metadata (name, exact geometry, active and
// zoom state) so restore can reproduce the full topology faithfully, not just
// the active window's layout. Returns nil if the session cannot be listed; the
// caller then relies on the whole-session Layout fallback.
func captureWindows(sessionName string) []WindowState {
	// Use the same printable delimiter as GetPanes: tmux escapes non-printable
	// bytes (e.g. \x1f) in format output, so a control-char separator would not
	// survive. Window names/layouts will not contain this token.
	sep := tmux.FieldSeparator
	format := "#{window_index}" + sep + "#{window_name}" + sep +
		"#{window_active}" + sep + "#{window_zoomed_flag}" + sep + "#{window_layout}"
	output, err := tmux.DefaultClient.Run("list-windows", "-t", tmux.TargetSession(sessionName), "-F", format)
	if err != nil {
		return nil
	}
	return parseWindowList(output, sep)
}

// parseWindowList parses the sep-delimited `list-windows` output produced by
// captureWindows into WindowState records. Split out as a pure function so the
// parsing is unit-testable without a live tmux server. Lines that are blank,
// under-delimited, or carry a non-numeric window index are skipped.
func parseWindowList(output, sep string) []WindowState {
	var windows []WindowState
	for _, line := range strings.Split(strings.TrimSpace(output), "\n") {
		if line == "" {
			continue
		}
		fields := strings.SplitN(line, sep, 5)
		if len(fields) < 5 {
			continue
		}
		idx, err := strconv.Atoi(strings.TrimSpace(fields[0]))
		if err != nil {
			continue
		}
		windows = append(windows, WindowState{
			Index:  idx,
			Name:   fields[1],
			Active: strings.TrimSpace(fields[2]) == "1",
			Zoomed: strings.TrimSpace(fields[3]) == "1",
			Layout: strings.TrimSpace(fields[4]),
		})
	}
	return windows
}

// countAgents counts agents by type from pane list.
func countAgents(panes []tmux.Pane) AgentConfig {
	config := AgentConfig{}
	for _, p := range panes {
		switch p.Type.Canonical() {
		case tmux.AgentClaude:
			config.Claude++
		case tmux.AgentCodex:
			config.Codex++
		case tmux.AgentGemini:
			config.Gemini++
		case tmux.AgentAntigravity:
			config.Antigravity++
		case tmux.AgentGrok:
			config.Grok++
		case tmux.AgentCursor:
			config.Cursor++
		case tmux.AgentWindsurf:
			config.Windsurf++
		case tmux.AgentAider:
			config.Aider++
		case tmux.AgentOpencode:
			config.Opencode++
		case tmux.AgentOmp:
			config.Omp++
		case tmux.AgentPi:
			config.Pi++
		case tmux.AgentOllama:
			config.Ollama++
		case tmux.AgentUser:
			config.User++
		}
	}
	return config
}

// mapPaneStates converts tmux panes to PaneState without performing provider
// discovery. Binding enrichment runs concurrently under a separate deadline.
func mapPaneStates(panes []tmux.Pane, _ string) []PaneState {
	states := make([]PaneState, len(panes))
	for i, p := range panes {
		states[i] = PaneState{
			Title:       p.Title,
			Index:       p.Index,
			WindowIndex: p.WindowIndex,
			AgentType:   string(p.Type),
			Model:       p.Variant,
			Active:      p.Active,
			Width:       p.Width,
			Height:      p.Height,
			PaneID:      p.ID,
		}
	}
	return states
}

// A missing option identifies a legacy pane. A present but unreadable launch
// record must fail capture rather than turn exact recovery into a default launch.
// Read each pane's cwd once, and use that same directory for transcript discovery.
func capturePaneLaunchState(ctx context.Context, states []PaneState) error {
	for i := range states {
		pane := &states[i]
		cwd, err := tmux.DefaultClient.RunContext(ctx, "display-message", "-p", "-t", pane.PaneID, "#{pane_current_path}")
		if err != nil {
			return fmt.Errorf("capturing pane %d.%d working directory: %w", pane.WindowIndex, pane.Index, err)
		}
		pane.WorkDir = strings.TrimSpace(cwd)
		if !savedDirectoryIsAbsolute(pane.WorkDir) {
			return fmt.Errorf("capturing pane %d.%d: working directory is not absolute", pane.WindowIndex, pane.Index)
		}
		agentType := tmux.ParsePaneAgentTypeOption(pane.AgentType)
		pane.LaunchSpec = nil
		if agentType == tmux.AgentUser || agentType == tmux.AgentUnknown {
			continue
		}
		spec, err := tmux.ReadPaneLaunchSpecContext(ctx, pane.PaneID)
		if err != nil {
			return fmt.Errorf("capturing pane %d.%d launch settings: %w", pane.WindowIndex, pane.Index, err)
		}
		if spec == nil {
			continue
		}
		if err := spec.Validate(agentType); err != nil {
			return fmt.Errorf("capturing pane %d.%d launch settings: %w", pane.WindowIndex, pane.Index, err)
		}
		pane.LaunchSpec = spec
		pane.Command = spec.Command
		pane.Model = spec.Model
	}
	return nil
}

// A save must describe one observed pane generation. A concurrent restart can
// otherwise combine an old transcript binding with a new command or account.
func verifyCapturedPanes(ctx context.Context, sessionName string, original []tmux.Pane, states []PaneState) error {
	current, err := tmux.GetPanesContext(ctx, sessionName)
	if err != nil {
		return fmt.Errorf("verifying saved pane generation: %w", err)
	}
	if len(current) != len(original) {
		return fmt.Errorf("session panes changed during capture; retry saving")
	}
	byID := make(map[string]tmux.Pane, len(current))
	for _, pane := range current {
		byID[pane.ID] = pane
	}
	for _, pane := range original {
		live, ok := byID[pane.ID]
		if !ok || live.PID != pane.PID || live.Type != pane.Type || live.Index != pane.Index || live.WindowIndex != pane.WindowIndex {
			return fmt.Errorf("pane %s changed during capture; retry saving", pane.ID)
		}
	}
	rechecked := append([]PaneState(nil), states...)
	if err := capturePaneLaunchState(ctx, rechecked); err != nil {
		return err
	}
	for i, pane := range states {
		if pane.WorkDir != rechecked[i].WorkDir || !reflect.DeepEqual(pane.LaunchSpec, rechecked[i].LaunchSpec) {
			return fmt.Errorf("pane %s launch settings or directory changed during capture; retry saving", pane.PaneID)
		}
	}
	return nil
}

func hasResumablePane(panes []tmux.Pane) bool {
	for _, pane := range panes {
		if agentsession.ResumeProvider(string(pane.Type)) != "" {
			return true
		}
	}
	return false
}

func samplePaneSessionBindings(
	ctx context.Context,
	panes []tmux.Pane,
	sessionCwd string,
	observedAt time.Time,
	discoverer paneBindingDiscoverer,
	pathLookup func(context.Context, string) string,
) []agentsession.BindingObservation {
	bindings := make([]agentsession.BindingObservation, len(panes))
	for index, pane := range panes {
		agentType := string(pane.Type)
		if agentsession.ResumeProvider(agentType) == "" {
			continue
		}
		if err := ctx.Err(); err != nil {
			bindings[index] = unavailablePaneSessionBinding(agentType, observedAt, err)
			continue
		}
		paneCwd := pathLookup(ctx, pane.ID)
		if paneCwd == "" {
			paneCwd = sessionCwd
		}
		bindings[index] = discoverer.ObserveBinding(ctx, agentType, paneCwd, pane.PID, observedAt)
	}
	return bindings
}

func awaitPaneSessionBindings(
	ctx context.Context,
	results <-chan []agentsession.BindingObservation,
	panes []tmux.Pane,
	observedAt time.Time,
) []agentsession.BindingObservation {
	select {
	case bindings := <-results:
		return bindings
	default:
	}
	select {
	case bindings := <-results:
		return bindings
	case <-ctx.Done():
		bindings := make([]agentsession.BindingObservation, len(panes))
		for index, pane := range panes {
			if agentsession.ResumeProvider(string(pane.Type)) != "" {
				bindings[index] = unavailablePaneSessionBinding(string(pane.Type), observedAt, ctx.Err())
			}
		}
		return bindings
	}
}

func unavailablePaneSessionBinding(agentType string, observedAt time.Time, err error) agentsession.BindingObservation {
	failureCode := "unavailable"
	switch err {
	case context.DeadlineExceeded:
		failureCode = "deadline_exceeded"
	case context.Canceled:
		failureCode = "cancelled"
	}
	return agentsession.BindingObservation{
		AgentType:   agentType,
		ObservedAt:  observedAt,
		Freshness:   agentsession.BindingUnavailable,
		FailureCode: failureCode,
	}
}

func applyPaneSessionBindings(states []PaneState, bindings []agentsession.BindingObservation) {
	limit := len(states)
	if len(bindings) < limit {
		limit = len(bindings)
	}
	for index := 0; index < limit; index++ {
		binding := bindings[index]
		if binding.Freshness == "" {
			continue
		}
		states[index].SessionID = binding.SessionID
		states[index].SessionProvider = binding.Provider
		states[index].SessionFile = binding.SourcePath
		states[index].SessionSource = binding.Source
		states[index].SessionObservedAt = binding.ObservedAt
		states[index].SessionSourceUpdated = binding.SourceUpdatedAt
		states[index].SessionFreshness = binding.Freshness
		states[index].SessionConfidence = binding.Confidence
		states[index].SessionFailureCode = binding.FailureCode
	}
}

// detectWorkDir attempts to detect the working directory for the session.
func detectWorkDir(sessionName string, panes []tmux.Pane) string {
	// Try to get the active pane's current path via tmux
	for _, p := range panes {
		if p.Active {
			output, err := tmux.DefaultClient.Run("display-message", "-t", tmux.ExactTarget(p.ID), "-p", "#{pane_current_path}")
			if err == nil && len(output) > 0 {
				path := strings.TrimSpace(output)
				if path != "" {
					return path
				}
			}
			break
		}
	}

	// Fallback: try the first pane if no active pane or it failed
	if len(panes) > 0 {
		output, err := tmux.DefaultClient.Run("display-message", "-t", tmux.ExactTarget(panes[0].ID), "-p", "#{pane_current_path}")
		if err == nil && len(output) > 0 {
			path := strings.TrimSpace(output)
			if path != "" {
				return path
			}
		}
	}

	// Fallback: try to determine from current process working directory
	if tmux.DefaultClient.Remote != "" {
		return "" // A local cwd or home cannot identify the remote project.
	}
	if cwd, err := os.Getwd(); err == nil {
		return cwd
	}

	// Final fallback: user home directory
	if homeDir, err := os.UserHomeDir(); err == nil {
		return homeDir
	}

	return ""
}

// getGitInfo extracts git branch, remote, and commit from a directory.
func getGitInfo(dir string) (branch, remote, commit string) {
	return getGitInfoWithTimeout(dir, 5*time.Second)
}

func getGitInfoWithTimeout(dir string, timeout time.Duration) (branch, remote, commit string) {
	if dir == "" {
		return "", "", ""
	}

	branch = runGitInfoCommand(dir, timeout, "rev-parse", "--abbrev-ref", "HEAD")
	remote = sanitizeGitRemote(runGitInfoCommand(dir, timeout, "remote", "get-url", "origin"))
	commit = runGitInfoCommand(dir, timeout, "rev-parse", "--short", "HEAD")

	return branch, remote, commit
}

func sanitizeGitRemote(raw string) string {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" || !strings.Contains(trimmed, "://") {
		return trimmed
	}
	u, err := url.Parse(trimmed)
	if err != nil {
		if idx := strings.Index(trimmed, "://"); idx >= 0 {
			rest := trimmed[idx+3:]
			endAuth := strings.IndexAny(rest, "/?#")
			authority := rest
			suffix := ""
			if endAuth >= 0 {
				authority = rest[:endAuth]
				suffix = rest[endAuth:]
			}
			if at := strings.LastIndex(authority, "@"); at >= 0 {
				return trimmed[:idx+3] + authority[at+1:] + suffix
			}
		}
		return trimmed
	}
	if u.User == nil {
		return trimmed
	}
	u.User = nil
	return u.String()
}

func runGitInfoCommand(dir string, timeout time.Duration, args ...string) string {
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()

	output, err := exec.CommandContext(ctx, "git", append([]string{"-C", dir}, args...)...).Output()
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(output))
}

// getLayout gets the current tmux layout for the session.
func getLayout(sessionName string) string {
	// Pane-qualified exact target: the bare `=name` form yields empty output
	// from `display-message -p` on tmux 3.4/3.6a (ntm#310).
	output, err := tmux.DefaultClient.Run("display-message", "-t", tmux.SessionPaneTarget(sessionName), "-p", "#{window_layout}")
	layout := strings.TrimSpace(output)
	if err != nil || layout == "" {
		return "tiled" // Default fallback
	}
	// Return the layout string as-is. tmux select-layout accepts both
	// named layouts (tiled, even-horizontal) and serialized geometry strings.
	return layout
}
