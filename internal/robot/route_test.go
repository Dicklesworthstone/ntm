package robot

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/Dicklesworthstone/ntm/internal/agentmail"
	"github.com/Dicklesworthstone/ntm/internal/config"
	ntmctx "github.com/Dicklesworthstone/ntm/internal/context"
	"github.com/Dicklesworthstone/ntm/internal/tmux"
	"github.com/Dicklesworthstone/ntm/tests/testutil"
)

func TestResolveRouteExcludeOptions(t *testing.T) {
	t.Parallel()

	agents := []ScoredAgent{
		{PaneID: "%1", WindowIndex: 1, PaneIndex: 0, AgentType: "cc"},
		{PaneID: "%2", WindowIndex: 2, PaneIndex: 0, AgentType: "cc"},
		{PaneID: "%3", WindowIndex: 2, PaneIndex: 1, AgentType: "cod"},
	}

	t.Run("window.pane excludes only matching physical pane", func(t *testing.T) {
		t.Parallel()
		parsed, err := parseRouteExcludeSelectors([]string{"2.0"})
		if err != nil {
			t.Fatalf("parseRouteExcludeSelectors(2.0): %v", err)
		}
		resolved := resolveRouteExcludeOptions(RouteOptions{ExcludePaneSelectors: []string{"2.0"}}, parsed, agents)
		after := ExcludePanes(agents, resolved.ExcludePanes, resolved.ExcludePaneIDs)
		if len(after) != 2 || after[0].PaneID != "%1" || after[1].PaneID != "%3" {
			t.Fatalf("2.0 should exclude only %%2 leaving [%%1 %%3], got %+v", after)
		}
		if key := routingStateFilterKey(resolved); !strings.Contains(key, "exclude_ids=%2") {
			t.Fatalf("filter key = %q, want exclude_ids=%%2", key)
		}
	})

	t.Run("pane ID and bare index combine without duplicates", func(t *testing.T) {
		t.Parallel()
		parsed, err := parseRouteExcludeSelectors([]string{"%1", "1"})
		if err != nil {
			t.Fatalf("parseRouteExcludeSelectors(%%1, 1): %v", err)
		}
		resolved := resolveRouteExcludeOptions(RouteOptions{ExcludePaneSelectors: []string{"%1", "1"}}, parsed, agents)
		after := ExcludePanes(agents, resolved.ExcludePanes, resolved.ExcludePaneIDs)
		if len(after) != 1 || after[0].PaneID != "%2" {
			t.Fatalf("%%1,1 should exclude %%1 and pane index 1 (%%3) leaving [%%2], got %+v", after)
		}
	})

	t.Run("unmatched W.P preserves deduplicated routing filter key", func(t *testing.T) {
		t.Parallel()
		parsed, err := parseRouteExcludeSelectors([]string{"9.0", "9.0"})
		if err != nil {
			t.Fatalf("parseRouteExcludeSelectors(9.0, 9.0): %v", err)
		}
		resolved := resolveRouteExcludeOptions(RouteOptions{ExcludePaneSelectors: []string{"9.0", "9.0"}}, parsed, agents)
		if key := routingStateFilterKey(resolved); key != "type=;exclude=;exclude_selectors=9.0" {
			t.Fatalf("filter key = %q, want type=;exclude=;exclude_selectors=9.0", key)
		}
	})

	t.Run("malformed selector rejected", func(t *testing.T) {
		t.Parallel()
		if _, err := parseRouteExcludeSelectors([]string{"abc"}); err == nil {
			t.Fatal("expected error for malformed selector")
		}
		out, code := GetRoute(RouteOptions{Session: "demo", ExcludePaneSelectors: []string{"abc"}})
		if code != 1 || out.ErrorCode != ErrCodeInvalidFlag {
			t.Fatalf("GetRoute invalid exclude = code %d errCode %q, want 1 / INVALID_FLAG", code, out.ErrorCode)
		}
	})
}

// The transport supplies two physical panes with the same window-local
// index. Context collection, pane parsing, classification and route selection
// all use their production implementations.
func installRouteIdentityTmux(t *testing.T) {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("tmux fixture requires /bin/sh")
	}
	hermeticGlobalConfig(t)
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	t.Setenv("XDG_DATA_HOME", t.TempDir())
	dir := t.TempDir()
	const script = `#!/bin/sh
case "$1" in
  has-session)
    if [ "$3" != "=route-identity" ]; then
      printf "can't find session: %s\n" "$3" >&2
      exit 1
    fi
    ;;
  list-panes)
    printf '%s\n' '%41_NTM_SEP_1_NTM_SEP_route-identity__cc_1_NTM_SEP_claude_NTM_SEP_120_NTM_SEP_40_NTM_SEP_1_NTM_SEP_1041_NTM_SEP_0_NTM_SEP_cc_NTM_SEP__NTM_SEP__NTM_SEP_0'
    printf '%s\n' '%51_NTM_SEP_1_NTM_SEP_route-identity__cc_2_NTM_SEP_claude_NTM_SEP_120_NTM_SEP_40_NTM_SEP_0_NTM_SEP_1051_NTM_SEP_1_NTM_SEP_cc_NTM_SEP__NTM_SEP__NTM_SEP_0'
    ;;
  capture-pane) printf 'claude >\n' ;;
  *) printf 'unexpected tmux command: %s\n' "$*" >&2; exit 97 ;;
esac
`
	path := filepath.Join(dir, "tmux")
	if err := os.WriteFile(path, []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("NTM_TMUX_BINARY", path)
	previous := tmux.DefaultClient
	tmux.DefaultClient = tmux.NewClient("")
	t.Cleanup(func() { tmux.DefaultClient = previous })
}

func TestRobotContextDistinguishesEstimatedWindows(t *testing.T) {
	if runIsolatedRobotTest(t) {
		return
	}
	installRouteIdentityTmux(t)
	prevProcess, prevPath := transcriptUsageForProcess, paneCurrentPath
	t.Cleanup(func() { transcriptUsageForProcess, paneCurrentPath = prevProcess, prevPath })
	paneCurrentPath = func(string) (string, bool) { return "", false }
	transcriptUsageForProcess = func(_ string, pid int) (*ntmctx.TranscriptUsage, bool) {
		return &ntmctx.TranscriptUsage{
			Model: "gemini-4-neon-xhigh", Tokens: 900000, UpdatedAt: time.Now(),
			WindowEstimated: pid == 1041,
		}, true
	}

	output, err := GetContext("route-identity", 1000)
	if err != nil || !output.Success || len(output.Agents) != 2 {
		t.Fatalf("context = %+v, %v", output, err)
	}
	for _, row := range output.Agents {
		estimated := row.PaneID == "%41"
		if row.Source != "transcript" || row.TranscriptTokens != 900000 ||
			row.WindowEstimated != estimated || (row.Confidence == "low") != estimated {
			t.Fatalf("incorrect transcript confidence: %+v", row)
		}
	}
	if output.Summary.EstimatedWindowCount != 1 || output.Summary.HighUsageCount != 1 ||
		output.AgentHints == nil || !slices.Equal(output.AgentHints.HighUsageAgents, []string{"1.1"}) ||
		!strings.Contains(strings.Join(output.AgentHints.Suggestions, " "), "high context usage") ||
		!strings.Contains(strings.Join(output.AgentHints.Suggestions, " "), "estimated windows") {
		t.Fatalf("context hints treated an estimate as evidence: %+v", output.AgentHints)
	}
	panes := []tmux.Pane{{ID: "%41", Type: tmux.AgentAntigravity, PID: 1041}, {ID: "%51", Type: tmux.AgentAntigravity, PID: 1051}}
	for source, usage := range map[string]map[string]float64{
		"routing": getContextUsageByPane("route-identity"),
		"alerts":  paneContextUsagePercents("route-identity", panes),
	} {
		if len(usage) != 1 || usage["%51"] != 90 {
			t.Fatalf("%s readings = %v, want only the configured window", source, usage)
		}
	}
}

func TestRoutePreservesUnknownContext(t *testing.T) {
	if runIsolatedRobotTest(t) {
		return
	}
	installRouteIdentityTmux(t)
	prevProcess, prevCwd, prevPath := transcriptUsageForProcess, transcriptUsageForCwd, paneCurrentPath
	t.Cleanup(func() {
		transcriptUsageForProcess, transcriptUsageForCwd, paneCurrentPath = prevProcess, prevCwd, prevPath
	})
	paneCurrentPath = func(string) (string, bool) { return "", false }
	transcriptUsageForCwd = func(string, string) (*ntmctx.TranscriptUsage, bool) { return nil, false }

	tests := []struct {
		name           string
		unknownSource  string
		measuredUsage  int
		allUnknown     bool
		excludeKnown   bool
		contextOnly    bool
		firstMeasured  bool
		wantPane       string
		wantUsage      float64
		wantCandidates int
	}{
		{name: "provisional window is neutral", unknownSource: "estimated", measuredUsage: 40, wantPane: "%51", wantUsage: 40, wantCandidates: 2},
		{name: "context-only ranking keeps unknown neutral", unknownSource: "estimated", measuredUsage: 40, contextOnly: true, wantPane: "%51", wantUsage: 40, wantCandidates: 2},
		{name: "scrollback estimate is not measured capacity", unknownSource: "missing", measuredUsage: 40, wantPane: "%51", wantUsage: 40, wantCandidates: 2},
		{name: "idle process-bound occupancy remains measured", unknownSource: "stale", firstMeasured: true, measuredUsage: 40, wantPane: "%51", wantUsage: 40, wantCandidates: 1},
		{name: "measured zero remains known", unknownSource: "missing", measuredUsage: 0, wantPane: "%51", wantUsage: 0, wantCandidates: 2},
		{name: "no measurements still permits routing", unknownSource: "missing", allUnknown: true, wantPane: "%41", wantUsage: 0, wantCandidates: 2},
		{name: "imputed fullness does not exclude unknown", unknownSource: "estimated", measuredUsage: 95, wantPane: "%41", wantUsage: 95, wantCandidates: 1},
		{name: "explicit filters define the scoring cohort", unknownSource: "estimated", measuredUsage: 40, excludeKnown: true, wantPane: "%41", wantUsage: 0, wantCandidates: 1},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			transcriptUsageForProcess = func(_ string, pid int) (*ntmctx.TranscriptUsage, bool) {
				usage := &ntmctx.TranscriptUsage{ContextWindow: 200000, UpdatedAt: time.Now()}
				if pid == 1051 {
					usage.Tokens = tt.measuredUsage * 2000
					return usage, !tt.allUnknown
				}
				if pid != 1041 || tt.unknownSource == "missing" {
					return nil, false
				}
				if tt.unknownSource == "estimated" {
					usage.WindowEstimated = true
				} else {
					usage.Tokens = 190000
					usage.UpdatedAt = time.Now().Add(-ntmctx.TranscriptFreshness - time.Minute)
				}
				return usage, true
			}
			cfg := config.Default()
			if tt.contextOnly {
				cfg.Routing.ContextWeight, cfg.Routing.StateWeight, cfg.Routing.RecencyWeight = 1, 0, 0
			}
			opts := RouteOptions{Session: "route-identity", Strategy: StrategyLeastLoaded, Config: cfg, NoPersist: true}
			if tt.excludeKnown {
				opts.ExcludePaneIDs = []string{"%51"}
			}

			output, code := GetRoute(opts)
			if code != 0 || !output.Success || len(output.Candidates) != tt.wantCandidates {
				t.Fatalf("route = %+v, code %d; want %d candidates", output, code, tt.wantCandidates)
			}
			for _, candidate := range output.Candidates {
				wantImputed := (candidate.PaneID == "%41" && !tt.firstMeasured) || tt.allUnknown
				if candidate.ContextUsage != tt.wantUsage || candidate.ContextImputed != wantImputed {
					t.Errorf("candidate = %+v, want context %v imputed=%t", candidate, tt.wantUsage, wantImputed)
				}
			}
			recommendation, err := GetRouteRecommendation(opts)
			if err != nil {
				t.Fatal(err)
			}
			for surface, rec := range map[string]*RouteRecommendation{"robot": output.Recommendation, "send": recommendation} {
				if rec == nil || rec.PaneID != tt.wantPane || rec.ContextUsage != tt.wantUsage || rec.ContextImputed != (tt.wantPane == "%41") {
					t.Errorf("%s recommendation = %+v, want %s with context %v imputed=%t", surface, rec, tt.wantPane, tt.wantUsage, tt.wantPane == "%41")
				}
			}
			encoded, err := json.Marshal(output)
			if err != nil || strings.Contains(string(encoded), `"context_imputed":true`) == tt.firstMeasured {
				t.Errorf("robot JSON must identify scoring estimates: %s, %v", encoded, err)
			}
		})
	}
}

func TestRouteIgnoresUnboundClaudeWorkspaceTranscript(t *testing.T) {
	if runIsolatedRobotTest(t) {
		return
	}
	installRouteIdentityTmux(t)
	home := t.TempDir()
	t.Setenv("HOME", home)
	workspace, peerWorkspace := filepath.Join(home, "workspace"), filepath.Join(home, "peer-workspace")
	transcriptPath := func(cwd, sessionID string) string {
		t.Helper()
		dir := filepath.Join(home, ".claude", "projects", ntmctx.MungeProjectPath(cwd))
		if err := os.MkdirAll(dir, 0700); err != nil {
			t.Fatal(err)
		}
		return filepath.Join(dir, sessionID+".jsonl")
	}
	supervisorPath := transcriptPath(workspace, "standalone-supervisor")
	workerPath := transcriptPath(workspace, "managed-worker")
	peerPath := transcriptPath(peerWorkspace, "managed-peer")
	writeUsage := func(path, sessionID string, tokens int) {
		t.Helper()
		record := fmt.Sprintf("{\"type\":\"assistant\",\"sessionId\":%q,\"timestamp\":%q,\"message\":{\"role\":\"assistant\",\"model\":\"claude-opus-4\",\"usage\":{\"input_tokens\":%d}}}\n",
			sessionID, time.Now().UTC().Format(time.RFC3339Nano), tokens)
		if err := os.WriteFile(path, []byte(record), 0600); err != nil {
			t.Fatal(err)
		}
	}
	writeUsage(peerPath, "managed-peer", 80000)
	previousProcess, previousCwd, previousPath := transcriptUsageForProcess, transcriptUsageForCwd, paneCurrentPath
	t.Cleanup(func() {
		transcriptUsageForProcess, transcriptUsageForCwd, paneCurrentPath = previousProcess, previousCwd, previousPath
	})
	paneCurrentPath = func(paneID string) (string, bool) {
		switch paneID {
		case "%41":
			return workspace, true
		case "%51":
			return peerWorkspace, true
		default:
			return "", false
		}
	}
	cwdLookups := 0
	transcriptUsageForCwd = func(provider, cwd string) (*ntmctx.TranscriptUsage, bool) {
		cwdLookups++
		return ntmctx.LatestAgentTranscriptUsage(provider, cwd, time.Time{})
	}
	workerBound := false
	// Only the process-binding boundary is controlled. JSONL accounting,
	// GetContext, the real scorer, and the send recommendation all run normally.
	transcriptUsageForProcess = func(provider string, pid int) (*ntmctx.TranscriptUsage, bool) {
		if provider != "claude" {
			t.Fatalf("unexpected provider %q", provider)
		}
		path := peerPath
		switch pid {
		case 1041:
			if !workerBound {
				return nil, false
			}
			path = workerPath
		case 1051:
		default:
			t.Fatalf("unexpected process %d", pid)
		}
		usage, err := ntmctx.ReadLatestTranscriptUsage(path)
		return usage, err == nil && usage != nil
	}
	for _, tc := range []struct {
		name             string
		bound            bool
		workerTokens     int
		supervisorTokens int
		wantUsage        float64
		wantExcluded     bool
		wantPane         string
	}{
		{"unbound worker ignores hot supervisor", false, 10000, 190000, 40, false, "%51"},
		{"unbound worker ignores cool supervisor", false, 190000, 10000, 40, false, "%51"},
		{"bound cool worker keeps its capacity", true, 10000, 190000, 5, false, "%41"},
		{"bound hot worker remains excluded", true, 190000, 10000, 95, true, "%51"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			workerBound = tc.bound
			cwdLookups = 0
			writeUsage(workerPath, "managed-worker", tc.workerTokens)
			writeUsage(supervisorPath, "standalone-supervisor", tc.supervisorTokens)
			now := time.Now()
			if err := os.Chtimes(workerPath, now.Add(-time.Minute), now.Add(-time.Minute)); err != nil {
				t.Fatal(err)
			}
			if err := os.Chtimes(supervisorPath, now, now); err != nil {
				t.Fatal(err)
			}
			latest, ok := ntmctx.LatestAgentTranscriptUsage("claude", workspace, time.Time{})
			if !ok || latest.Path != supervisorPath || latest.Tokens != tc.supervisorTokens {
				t.Fatalf("fixture did not expose the unrelated supervisor as newest: %+v", latest)
			}
			output, err := GetContext("route-identity", 1000)
			if err != nil || output == nil || !output.Success || len(output.Agents) != 2 {
				t.Fatalf("context = %+v, %v; want both workers", output, err)
			}
			for _, row := range output.Agents {
				if row.PaneID == "%41" && !tc.bound {
					if row.Source != "scrollback_estimate" || row.Confidence != "low" || row.TranscriptPath != "" || row.TranscriptTokens != 0 {
						t.Fatalf("unbound worker inherited supervisor accounting: %+v", row)
					}
					continue
				}
				wantPath, wantUsage := peerPath, 40.0
				if row.PaneID == "%41" {
					wantPath, wantUsage = workerPath, tc.wantUsage
				}
				if row.Source != "transcript" || row.TranscriptPath != wantPath || row.UsagePercent != wantUsage {
					t.Fatalf("process-bound worker lost its own accounting: %+v", row)
				}
			}
			routingConfig := DefaultRoutingConfig()
			routingConfig.ContextWeight, routingConfig.StateWeight, routingConfig.RecencyWeight = 1, 0, 0
			scored, err := NewAgentScorer(routingConfig).ScoreAgents("route-identity", "")
			if err != nil || len(scored) != 2 {
				t.Fatalf("scoring = %+v, %v; want both workers", scored, err)
			}
			for _, candidate := range scored {
				if candidate.PaneID != "%41" {
					continue
				}
				if candidate.ContextImputed == tc.bound || candidate.ContextUsage != tc.wantUsage || candidate.Excluded != tc.wantExcluded ||
					candidate.ScoreDetail.ContextScore != 100-tc.wantUsage {
					t.Fatalf("routing treated workspace correlation as worker capacity: %+v", candidate)
				}
				if tc.wantExcluded && candidate.ExcludeReason != "context usage above threshold" {
					t.Fatalf("bound hot worker was excluded for an unrelated reason: %+v", candidate)
				}
			}
			cfg := config.Default()
			cfg.Routing.ContextWeight, cfg.Routing.StateWeight, cfg.Routing.RecencyWeight = 1, 0, 0
			opts := RouteOptions{Session: "route-identity", Strategy: StrategyLeastLoaded, Config: cfg, NoPersist: true}
			route, code := GetRoute(opts)
			wantCandidates := 2
			if tc.wantExcluded {
				wantCandidates = 1
			}
			if code != 0 || route == nil || !route.Success || len(route.Candidates) != wantCandidates {
				t.Fatalf("robot route = %+v, code %d; want %d candidates", route, code, wantCandidates)
			}
			recommendation, err := GetRouteRecommendation(opts)
			if err != nil {
				t.Fatal(err)
			}
			for surface, selected := range map[string]*RouteRecommendation{"robot": route.Recommendation, "send": recommendation} {
				if selected == nil || selected.PaneID != tc.wantPane || selected.ContextImputed {
					t.Fatalf("%s selected %+v, want measured worker %s", surface, selected, tc.wantPane)
				}
			}
			if cwdLookups != 0 {
				t.Fatalf("Claude routing consulted workspace transcripts %d times", cwdLookups)
			}
		})
	}
}

func TestRouteKeepsContextAndExclusionsWithPhysicalPane(t *testing.T) {
	if !isIsolatedRobotTestChild() {
		t.Parallel()
	}
	if isIsolatedRobotTestChild() {
		installRouteIdentityTmux(t)
		prevProcess, prevCwd, prevPath := transcriptUsageForProcess, transcriptUsageForCwd, paneCurrentPath
		t.Cleanup(func() {
			transcriptUsageForProcess, transcriptUsageForCwd, paneCurrentPath = prevProcess, prevCwd, prevPath
		})
		paneCurrentPath = func(string) (string, bool) { return "", false }
		transcriptUsageForCwd = func(string, string) (*ntmctx.TranscriptUsage, bool) { return nil, false }
		transcriptUsageForProcess = func(_ string, pid int) (*ntmctx.TranscriptUsage, bool) {
			tokens, ok := map[int]int{1041: 190000, 1051: 10000}[pid]
			if !ok {
				return nil, false
			}
			return &ntmctx.TranscriptUsage{Tokens: tokens, ContextWindow: 200000, UpdatedAt: time.Now()}, true
		}

		contextOutput, err := GetContext("route-identity", 1000)
		if err != nil || !contextOutput.Success || len(contextOutput.Agents) != 2 {
			t.Fatalf("context = %+v, %v; want two agents", contextOutput, err)
		}
		for _, agent := range contextOutput.Agents {
			wantPane, wantUsage := "0.1", 95.0
			if agent.PaneID == "%51" {
				wantPane, wantUsage = "1.1", 5
			} else if agent.PaneID != "%41" {
				t.Fatalf("context returned unexpected physical identity: %+v", agent)
			}
			if agent.Pane != wantPane || agent.PaneIdx != 1 || agent.UsagePercent != wantUsage || agent.Source != "transcript" {
				t.Errorf("context agent = %+v, want %s at %.0f%%", agent, wantPane, wantUsage)
			}
		}

		scored, err := NewAgentScorer(DefaultRoutingConfig()).ScoreAgents("route-identity", "")
		if err != nil || len(scored) != 2 {
			t.Fatalf("scored agents = %+v, %v; want both physical panes", scored, err)
		}
		for _, agent := range scored {
			wantUsage, wantExcluded := 95.0, true
			if agent.PaneID == "%51" {
				wantUsage, wantExcluded = 5, false
			}
			if agent.ContextUsage != wantUsage || agent.Excluded != wantExcluded {
				t.Errorf("scored agent = %+v, want context %.0f%% excluded=%t", agent, wantUsage, wantExcluded)
			}
		}
	}

	tests := []struct {
		name       string
		threshold  float64
		excludeIDs []string
		excludeIdx []int
		want       string
		candidates int
	}{
		{name: "full pane is excluded", threshold: 85, want: "%51", candidates: 1},
		{name: "threshold boundary is eligible", threshold: 95, want: "%41", candidates: 2},
		{name: "exclude first window only", threshold: 100, excludeIDs: []string{"%41"}, want: "%51", candidates: 1},
		{name: "exclude second window only", threshold: 100, excludeIDs: []string{"%51"}, want: "%41", candidates: 1},
		{name: "numeric exclusion still matches local index", threshold: 100, excludeIdx: []int{1}, candidates: 0},
		{name: "unknown identity excludes nothing", threshold: 100, excludeIDs: []string{"%99"}, want: "%41", candidates: 2},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if runIsolatedRobotTest(t) {
				return
			}
			cfg := config.Default()
			cfg.Routing.ExcludeContextAbove = tt.threshold
			opts := RouteOptions{
				Session: "route-identity", Strategy: StrategySticky, LastAgent: "%41",
				ExcludePanes: tt.excludeIdx, ExcludePaneIDs: tt.excludeIDs,
				Config: cfg, NoPersist: true,
			}
			output, code := GetRoute(opts)
			if code != 0 || !output.Success || len(output.Candidates) != tt.candidates {
				t.Fatalf("route = %+v, code %d; want %d candidates", output, code, tt.candidates)
			}
			recommendation, err := GetRouteRecommendation(opts)
			if err != nil {
				t.Fatal(err)
			}
			for surface, rec := range map[string]*RouteRecommendation{"robot": output.Recommendation, "send": recommendation} {
				if tt.want == "" {
					if rec != nil {
						t.Errorf("%s recommended excluded pane: %+v", surface, rec)
					}
					continue
				}
				if rec == nil || rec.PaneID != tt.want {
					t.Errorf("%s recommendation = %+v, want %s", surface, rec, tt.want)
				}
			}
			if tt.threshold == 85 && (len(output.Excluded) != 1 || output.Excluded[0].PaneID != "%41" || !strings.Contains(output.Excluded[0].Reason, "context")) {
				t.Errorf("full pane missing from context exclusions: %+v", output.Excluded)
			}
			if tt.want != "" {
				wantCommand := fmt.Sprintf("ntm --robot-send=route-identity --panes=%s --msg='YOUR_MESSAGE'", tt.want)
				if output.AgentHints == nil || output.AgentHints.SendCommand != wantCommand {
					t.Errorf("route hint lost physical target: %+v, want %q", output.AgentHints, wantCommand)
				}
			}
		})
	}
	if usage := getContextUsageByPane("missing-session"); usage != nil {
		t.Errorf("unavailable context = %v, want nil", usage)
	}
}

func TestRouteOptions(t *testing.T) {
	t.Parallel()
	opts := RouteOptions{
		Session:      "test",
		Strategy:     StrategyLeastLoaded,
		AgentType:    "claude",
		ExcludePanes: []int{1, 2},
	}

	if opts.Session != "test" {
		t.Errorf("Session = %s, want 'test'", opts.Session)
	}
	if opts.Strategy != StrategyLeastLoaded {
		t.Errorf("Strategy = %s, want %s", opts.Strategy, StrategyLeastLoaded)
	}
	if opts.AgentType != "claude" {
		t.Errorf("AgentType = %s, want 'claude'", opts.AgentType)
	}
	if len(opts.ExcludePanes) != 2 {
		t.Errorf("ExcludePanes len = %d, want 2", len(opts.ExcludePanes))
	}
}

func TestRoutePaneAgentTypePrefersParsedPaneType(t *testing.T) {
	t.Parallel()

	pane := tmux.Pane{
		Title:   "custom title",
		Type:    tmux.AgentClaude,
		Command: "claude --print",
	}

	if got := routePaneAgentType(pane); got != "claude" {
		t.Fatalf("routePaneAgentType() = %q, want %q", got, "claude")
	}
}

func TestRoutePaneAgentTypeFallsBackToTitle(t *testing.T) {
	t.Parallel()

	pane := tmux.Pane{
		Title:   "myproj__cod_2",
		Type:    tmux.AgentUnknown,
		Command: "zsh",
	}

	if got := routePaneAgentType(pane); got != "codex" {
		t.Fatalf("routePaneAgentType() = %q, want %q", got, "codex")
	}
}

func TestRouteOutput(t *testing.T) {
	t.Parallel()
	output := RouteOutput{
		RobotResponse: NewRobotResponse(true),
		Session:       "myproject",
		Strategy:      StrategyLeastLoaded,
		Candidates:    []RouteCandidate{},
		Excluded:      []RouteExcluded{},
	}

	if !output.Success {
		t.Error("Success should be true")
	}
	if output.Session != "myproject" {
		t.Errorf("Session = %s, want 'myproject'", output.Session)
	}
	if output.Strategy != StrategyLeastLoaded {
		t.Errorf("Strategy = %s, want %s", output.Strategy, StrategyLeastLoaded)
	}
}

func TestRouteRecommendation(t *testing.T) {
	t.Parallel()
	rec := RouteRecommendation{
		PaneID:       "cc_1",
		PaneIndex:    1,
		AgentType:    "cc",
		Score:        85.5,
		Reason:       "highest score",
		ContextUsage: 30.0,
		State:        "WAITING",
	}

	if rec.PaneID != "cc_1" {
		t.Errorf("PaneID = %s, want 'cc_1'", rec.PaneID)
	}
	if rec.PaneIndex != 1 {
		t.Errorf("PaneIndex = %d, want 1", rec.PaneIndex)
	}
	if rec.Score != 85.5 {
		t.Errorf("Score = %f, want 85.5", rec.Score)
	}
}

func TestRouteCandidate(t *testing.T) {
	t.Parallel()
	candidate := RouteCandidate{
		PaneID:       "cc_2",
		PaneIndex:    2,
		AgentType:    "cc",
		Score:        70.0,
		ContextUsage: 50.0,
		State:        "WAITING",
		StateScore:   100.0,
		RecencyScore: 50.0,
	}

	if candidate.StateScore != 100.0 {
		t.Errorf("StateScore = %f, want 100.0", candidate.StateScore)
	}
	if candidate.RecencyScore != 50.0 {
		t.Errorf("RecencyScore = %f, want 50.0", candidate.RecencyScore)
	}
}

func TestRouteExcluded(t *testing.T) {
	t.Parallel()
	excluded := RouteExcluded{
		PaneID:    "cc_3",
		PaneIndex: 3,
		AgentType: "cc",
		Reason:    "agent in ERROR state",
		State:     "ERROR",
	}

	if excluded.Reason != "agent in ERROR state" {
		t.Errorf("Reason = %s, want 'agent in ERROR state'", excluded.Reason)
	}
	if excluded.State != "ERROR" {
		t.Errorf("State = %s, want 'ERROR'", excluded.State)
	}
}

func TestRouteAgentHints(t *testing.T) {
	t.Parallel()
	hints := RouteAgentHints{
		Summary:     "Route to cc (pane %41) with score 85.5 - WAITING",
		SendCommand: "ntm --robot-send=test --panes=%41 --msg='YOUR_MESSAGE'",
		Suggestions: []string{"Primary strategy succeeded"},
	}

	if hints.Summary == "" {
		t.Error("Summary should not be empty")
	}
	if hints.SendCommand == "" {
		t.Error("SendCommand should not be empty")
	}
	if len(hints.Suggestions) != 1 {
		t.Errorf("Suggestions len = %d, want 1", len(hints.Suggestions))
	}
}

func TestGenerateRouteHints(t *testing.T) {
	t.Parallel()
	t.Run("with recommendation", func(t *testing.T) {
		t.Parallel()
		opts := RouteOptions{Session: "test"}
		output := RouteOutput{
			Recommendation: &RouteRecommendation{
				PaneID:    "%41",
				PaneIndex: 1,
				AgentType: "cc",
				Score:     85.5,
				State:     "WAITING",
			},
		}

		hints := generateRouteHints(opts, output)
		if hints.Summary == "" {
			t.Error("Summary should not be empty")
		}
		if hints.SendCommand != "ntm --robot-send=test --panes=%41 --msg='YOUR_MESSAGE'" {
			t.Errorf("SendCommand = %q, want the exact physical pane ID", hints.SendCommand)
		}
	})

	t.Run("no candidates", func(t *testing.T) {
		t.Parallel()
		opts := RouteOptions{Session: "test"}
		output := RouteOutput{
			Candidates: []RouteCandidate{},
			Excluded: []RouteExcluded{
				{PaneID: "cc_1", Reason: "excluded"},
			},
		}

		hints := generateRouteHints(opts, output)
		if hints.Summary == "" {
			t.Error("Summary should not be empty")
		}
		if len(hints.Suggestions) == 0 {
			t.Error("Suggestions should not be empty for no agents")
		}
	})

	t.Run("fallback used", func(t *testing.T) {
		t.Parallel()
		opts := RouteOptions{Session: "test"}
		output := RouteOutput{
			FallbackUsed: true,
			Candidates:   []RouteCandidate{{PaneID: "cc_1"}},
		}

		hints := generateRouteHints(opts, output)
		found := false
		for _, s := range hints.Suggestions {
			if s == "Primary strategy failed - fallback was used" {
				found = true
				break
			}
		}
		if !found {
			t.Error("Should mention fallback was used")
		}
	})

	t.Run("affinity fallback explains the missing holder", func(t *testing.T) {
		t.Parallel()
		opts := RouteOptions{Session: "test", Strategy: StrategyAffinity}
		output := RouteOutput{
			FallbackUsed: true,
			Candidates:   []RouteCandidate{{PaneID: "cc_1"}},
		}

		hints := generateRouteHints(opts, output)
		joined := strings.Join(hints.Suggestions, "\n")
		if !strings.Contains(joined, "No available agent holds Agent Mail reservations") || !strings.Contains(joined, "least-loaded fallback") {
			t.Errorf("affinity fallback suggestions = %q, want the no-holder explanation", hints.Suggestions)
		}
	})
}

func TestRouteStrategyNames(t *testing.T) {
	t.Parallel()
	names := strategyNames()
	if len(names) != 8 {
		t.Errorf("strategyNames() returned %d names, want 8", len(names))
	}

	expected := map[string]bool{
		"least-loaded":          true,
		"first-available":       true,
		"round-robin":           true,
		"round-robin-available": true,
		"random":                true,
		"sticky":                true,
		"explicit":              true,
		"affinity":              true,
	}

	for _, name := range names {
		if !expected[name] {
			t.Errorf("Unexpected strategy name: %s", name)
		}
	}
}

func TestGetRoute_MissingSession(t *testing.T) {
	t.Parallel()
	out, code := GetRoute(RouteOptions{Strategy: StrategyLeastLoaded})
	if code == 0 {
		t.Fatal("expected non-zero exit code for missing session")
	}
	if out.Success {
		t.Error("expected Success=false for missing session")
	}
	if out.ErrorCode != ErrCodeInvalidFlag {
		t.Errorf("ErrorCode = %q, want %q", out.ErrorCode, ErrCodeInvalidFlag)
	}
	if !strings.Contains(out.Error, "session name") {
		t.Errorf("Error = %q", out.Error)
	}
}

func TestGetRoute_InvalidStrategy(t *testing.T) {
	t.Parallel()
	out, code := GetRoute(RouteOptions{
		Session:  "fake-session",
		Strategy: StrategyName("bogus"),
	})
	if code == 0 {
		t.Fatal("expected non-zero exit code for invalid strategy")
	}
	if out.Success {
		t.Error("expected Success=false for invalid strategy")
	}
	if out.ErrorCode != ErrCodeInvalidFlag {
		t.Errorf("ErrorCode = %q, want %q", out.ErrorCode, ErrCodeInvalidFlag)
	}
	if !strings.Contains(out.Error, "invalid strategy") {
		t.Errorf("Error = %q", out.Error)
	}
}

// TestGetRoute_AffinityRequiresMessage: affinity ranks agents by the files
// the routed message names, so an affinity route with no message could only
// ever fall back to least-loaded. It must fail as INVALID_ARGS (before any
// tmux lookup) rather than quietly answer a different question.
func TestGetRoute_AffinityRequiresMessage(t *testing.T) {
	t.Parallel()
	for _, prompt := range []string{"", "   \n\t"} {
		out, code := GetRoute(RouteOptions{
			Session:  "fake-session",
			Strategy: StrategyAffinity,
			Prompt:   prompt,
		})
		if code == 0 || out.Success {
			t.Fatalf("prompt %q: affinity route without a message succeeded (code %d)", prompt, code)
		}
		if out.ErrorCode != ErrCodeInvalidArgs {
			t.Errorf("prompt %q: ErrorCode = %q, want %q", prompt, out.ErrorCode, ErrCodeInvalidArgs)
		}
		if !strings.Contains(out.Error, "needs the message being routed") || !strings.Contains(out.Hint, "--msg") {
			t.Errorf("prompt %q: error/hint do not explain the missing message: %q / %q", prompt, out.Error, out.Hint)
		}
	}

	// With a message the request is valid and proceeds to the session check.
	session := fmt.Sprintf("ntm-missing-%d", time.Now().UnixNano())
	out, _ := GetRoute(RouteOptions{Session: session, Strategy: StrategyAffinity, Prompt: "Fix internal/robot/routing.go"})
	if out.ErrorCode != ErrCodeSessionNotFound {
		t.Fatalf("affinity route with a message: ErrorCode = %q, want %q (validation must pass)", out.ErrorCode, ErrCodeSessionNotFound)
	}
}

func TestGetRoute_SessionNotFound(t *testing.T) {
	t.Parallel()
	session := fmt.Sprintf("ntm-missing-%d", time.Now().UnixNano())
	out, code := GetRoute(RouteOptions{
		Session:  session,
		Strategy: StrategyLeastLoaded,
	})
	if code == 0 {
		t.Fatal("expected non-zero exit code for missing session")
	}
	if out.Success {
		t.Error("expected Success=false for missing session")
	}
	if out.ErrorCode != ErrCodeSessionNotFound {
		t.Errorf("ErrorCode = %q, want %q", out.ErrorCode, ErrCodeSessionNotFound)
	}
	if !strings.Contains(out.Error, session) {
		t.Errorf("Error should mention session name, got %q", out.Error)
	}
}

func TestGetRouteRecommendation_Errors(t *testing.T) {
	t.Parallel()
	if _, err := GetRouteRecommendation(RouteOptions{}); err == nil {
		t.Fatal("expected error for missing session")
	}

	if _, err := GetRouteRecommendation(RouteOptions{
		Session:  "fake-session",
		Strategy: StrategyName("bogus"),
	}); err == nil {
		t.Fatal("expected error for invalid strategy")
	}

	if _, err := GetRouteRecommendation(RouteOptions{
		Session:  "fake-session",
		Strategy: StrategyAffinity,
	}); err == nil || !strings.Contains(err.Error(), "needs the message being routed") {
		t.Fatalf("affinity recommendation without a prompt: err = %v, want the missing-message error", err)
	}

	session := fmt.Sprintf("ntm-missing-%d", time.Now().UnixNano())
	if _, err := GetRouteRecommendation(RouteOptions{
		Session:  session,
		Strategy: StrategyLeastLoaded,
	}); err == nil {
		t.Fatal("expected error for missing session")
	}
}

// TestGetRoute_AffinityRoutesToReservationHolder is the end-to-end proof for
// the affinity strategy on the --robot-route surface: a real tmux session
// with two claude panes, a stub Agent Mail server holding a live reservation
// on internal/robot/*.go for GreenCastle, and the persisted session agent
// registry mapping GreenCastle to the pane least-loaded passes over. With
// [routing] affinity_enabled left off, affinity must still route a prompt
// naming a reserved file to the holder as its primary selection, and a
// prompt naming no reserved file must fall back to least-loaded, saying so.
func TestGetRoute_AffinityRoutesToReservationHolder(t *testing.T) {
	testutil.RequireTmuxThrottled(t)
	hermeticGlobalConfig(t)
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	t.Setenv("AGENT_MAIL_URL", "")
	t.Setenv("AGENT_MAIL_TOKEN", "")
	resetSharedReservationCaches(t)

	session := fmt.Sprintf("ntm-affinity-route-%d", time.Now().UnixNano())
	if err := tmux.CreateSession(session, ""); err != nil {
		t.Fatalf("create tmux session: %v", err)
	}
	t.Cleanup(func() { _ = tmux.DefaultClient.KillSession(session) })
	if _, err := tmux.DefaultClient.Run("split-window", "-d", "-t", session); err != nil {
		t.Fatalf("split window: %v", err)
	}
	panes, err := tmux.GetPanes(session)
	if err != nil {
		t.Fatalf("get panes: %v", err)
	}
	if len(panes) != 2 {
		t.Fatalf("setup produced %d panes, want 2: %+v", len(panes), panes)
	}
	for _, pane := range panes {
		if _, err := tmux.DefaultClient.Run("respawn-pane", "-k", "-t", pane.ID, "cat"); err != nil {
			t.Fatalf("respawn %s: %v", pane.ID, err)
		}
		if err := tmux.DefaultClient.SetPaneAgentTypeContext(t.Context(), pane.ID, tmux.AgentClaude); err != nil {
			t.Fatalf("record agent type on %s: %v", pane.ID, err)
		}
	}

	expires := time.Now().Add(1 * time.Hour).UTC().Format(time.RFC3339)
	created := time.Now().Add(-1 * time.Hour).UTC().Format(time.RFC3339)
	server := newStubAgentMailReservationServer(t, fmt.Sprintf(
		`[{"id":1,"agent":"GreenCastle","path_pattern":"internal/robot/*.go","exclusive":true,"reason":"affinity","created_ts":%q,"expires_ts":%q}]`,
		created, expires))
	cfg := affinityWireConfig(server.URL)
	cfg.Routing.AffinityEnabled = false // the affinity strategy is its own opt-in

	baseline, code := GetRoute(RouteOptions{Session: session, Strategy: StrategyLeastLoaded, Config: cfg})
	if code != 0 || baseline.Recommendation == nil || len(baseline.Candidates) != 2 {
		t.Fatalf("least-loaded baseline = code %d recommendation %+v candidates %+v excluded %+v, want a pick over 2 candidates",
			code, baseline.Recommendation, baseline.Candidates, baseline.Excluded)
	}
	holderID := ""
	for _, candidate := range baseline.Candidates {
		if candidate.PaneID != baseline.Recommendation.PaneID {
			holderID = candidate.PaneID
		}
	}
	if err := agentmail.SaveSessionAgentRegistry(&agentmail.SessionAgentRegistry{
		SessionName: session,
		ProjectKey:  t.TempDir(),
		PaneIDMap:   map[string]string{holderID: "GreenCastle"},
	}); err != nil {
		t.Fatalf("save session agent registry: %v", err)
	}

	routed, code := GetRoute(RouteOptions{
		Session:  session,
		Strategy: StrategyAffinity,
		Prompt:   "Fix the scoring bug in internal/robot/routing.go",
		Config:   cfg,
	})
	if code != 0 || routed.Recommendation == nil {
		t.Fatalf("affinity route = code %d %+v, want a recommendation", code, routed)
	}
	if routed.Recommendation.PaneID != holderID || routed.FallbackUsed {
		t.Fatalf("affinity recommendation = %s (fallback_used %v), want reservation holder %s as the primary selection (least-loaded picked %s)",
			routed.Recommendation.PaneID, routed.FallbackUsed, holderID, baseline.Recommendation.PaneID)
	}
	for _, candidate := range routed.Candidates {
		want := 0.0
		if candidate.PaneID == holderID {
			want = 1
		}
		if candidate.AffinityMatch != want {
			t.Errorf("candidate %s affinity_match = %v, want %v", candidate.PaneID, candidate.AffinityMatch, want)
		}
	}
	if w := routed.Recommendation.ReservationWarning; w != nil {
		t.Errorf("routing to the only holder warned %+v, want no reservation_warning", w)
	}

	// With the holder excluded the pick edits GreenCastle's reserved file.
	other, code := GetRoute(RouteOptions{
		Session:        session,
		Strategy:       StrategyAffinity,
		Prompt:         "Fix the scoring bug in internal/robot/routing.go",
		Config:         cfg,
		ExcludePaneIDs: []string{holderID},
	})
	if code != 0 || other.Recommendation == nil || other.Recommendation.PaneID == holderID {
		t.Fatalf("route excluding the holder = code %d %+v, want a non-holder recommendation", code, other.Recommendation)
	}
	w := other.Recommendation.ReservationWarning
	if w == nil || w.SelectedHas || !reflect.DeepEqual(w.Holders, []string{"GreenCastle"}) ||
		!reflect.DeepEqual(w.Paths, []string{"internal/robot/routing.go"}) {
		t.Fatalf("reservation_warning = %+v, want GreenCastle holding internal/robot/routing.go", w)
	}
	if other.AgentHints == nil || !strings.Contains(strings.Join(other.AgentHints.Suggestions, "\n"), "reserved by GreenCastle") {
		t.Errorf("route hints %+v do not mention the reservation holder", other.AgentHints)
	}

	unreserved, code := GetRoute(RouteOptions{
		Session:  session,
		Strategy: StrategyAffinity,
		Prompt:   "Update docs/README.md",
		Config:   cfg,
	})
	if code != 0 || unreserved.Recommendation == nil {
		t.Fatalf("unreserved affinity route = code %d %+v, want a recommendation", code, unreserved)
	}
	if !unreserved.FallbackUsed || unreserved.Recommendation.PaneID != baseline.Recommendation.PaneID {
		t.Fatalf("unreserved affinity route = %s (fallback_used %v), want the least-loaded fallback %s",
			unreserved.Recommendation.PaneID, unreserved.FallbackUsed, baseline.Recommendation.PaneID)
	}
	if routed.ReservationSummary == nil || routed.ReservationSummary.Active != 1 ||
		!reflect.DeepEqual(routed.ReservationSummary.Holders, []string{"GreenCastle"}) ||
		!reflect.DeepEqual(routed.ReservationSummary.Patterns, []string{"internal/robot/*.go"}) {
		t.Fatalf("routed.ReservationSummary = %+v, want 1 active reservation for GreenCastle on internal/robot/*.go", routed.ReservationSummary)
	}

	sendRec, err := GetRouteRecommendation(RouteOptions{
		Session:   session,
		Strategy:  StrategyAffinity,
		Prompt:    "Fix the scoring bug in internal/robot/routing.go",
		Config:    cfg,
		NoPersist: true,
	})
	if err != nil || sendRec == nil || sendRec.PaneID != holderID {
		t.Fatalf("GetRouteRecommendation(affinity) = %+v, err=%v, want holder %s", sendRec, err, holderID)
	}
}

func TestSummarizeRouteReservations(t *testing.T) {
	t.Parallel()
	if got := summarizeRouteReservations(nil); got != nil {
		t.Fatalf("summarizeRouteReservations(nil) = %+v, want nil", got)
	}
	now := time.Now()
	releasedAt := agentmail.FlexTime{Time: now.Add(-5 * time.Minute)}
	cache := NewReservationCache(nil, "/proj", 30*time.Second)
	cache.reservations = []agentmail.FileReservation{
		{
			ID:          1,
			AgentName:   "BlueLake",
			PathPattern: "internal/robot/*.go",
			ExpiresTS:   agentmail.FlexTime{Time: now.Add(30 * time.Minute)},
		},
		{
			ID:          2,
			AgentName:   "AmberFox",
			PathPattern: "internal/cli/*.go",
			ExpiresTS:   agentmail.FlexTime{Time: now.Add(-1 * time.Minute)}, // expired
		},
		{
			ID:          3,
			AgentName:   "CrimsonOwl",
			PathPattern: "docs/*.md",
			ExpiresTS:   agentmail.FlexTime{Time: now.Add(30 * time.Minute)},
			ReleasedTS:  &releasedAt, // released
		},
	}
	summary := summarizeRouteReservations(cache)
	if summary == nil {
		t.Fatal("expected non-nil summary")
	}
	if summary.TotalCached != 3 || summary.Active != 1 {
		t.Fatalf("summary counts = total:%d active:%d, want total:3 active:1", summary.TotalCached, summary.Active)
	}
	if !reflect.DeepEqual(summary.Holders, []string{"BlueLake"}) {
		t.Fatalf("summary.Holders = %v, want [BlueLake]", summary.Holders)
	}
	if !reflect.DeepEqual(summary.Patterns, []string{"internal/robot/*.go"}) {
		t.Fatalf("summary.Patterns = %v, want [internal/robot/*.go]", summary.Patterns)
	}
}

// S2-F3: the summary counted a reservation with no expiry as expired, while
// the routing cache it summarizes (and the warning it accompanies) holds it
// active, so --robot-route warned about a holder its summary left out.
func TestSummarizeRouteReservationsAgreesWithTheCacheOnNoExpiry(t *testing.T) {
	t.Parallel()
	cfg := DefaultRoutingConfig()
	cfg.AgentMail.Enabled = true
	scorer := NewAgentScorer(cfg)
	cache := NewReservationCache(nil, "/test", 30*time.Second)
	cache.reservations = []agentmail.FileReservation{
		{ID: 1, AgentName: "GreenCastle", PathPattern: "internal/robot/routing.go", Exclusive: true}, // no expiry
	}
	scorer.SetReservationCache(cache)
	warning := scorer.CheckReservationWarning("Fix internal/robot/routing.go", "%9")
	if warning == nil || !slices.Contains(warning.Holders, "GreenCastle") {
		t.Fatalf("routing warning = %+v, want GreenCastle holding the named file", warning)
	}
	summary := summarizeRouteReservations(cache)
	if summary == nil || summary.Active != 1 || !reflect.DeepEqual(summary.Holders, []string{"GreenCastle"}) {
		t.Fatalf("summary = %+v, want the no-expiry reservation active, as the warning holds it", summary)
	}
}

// TestRouteReservationWarning pins when a routing pick reports reservations:
// only when another agent holds a file the message names, never for the sole
// holder, and never without a wired reservation cache.
func TestRouteReservationWarning(t *testing.T) {
	t.Parallel()
	cfg := DefaultRoutingConfig()
	cfg.AgentMail.Enabled = true
	scorer := NewAgentScorer(cfg)
	cache := NewReservationCache(nil, "/test", 30*time.Second)
	cache.pathToAgents = map[string][]string{
		"internal/robot/*.go": {"GreenCastle"},
		"docs/*.md":           {"GreenCastle", "BlueLake"},
	}
	scorer.SetReservationCache(cache)
	scorer.MapPaneToAgent("%1", "GreenCastle")
	scorer.MapPaneToAgent("%2", "RedFox")

	if w := routeReservationWarning(scorer, "Fix internal/robot/routing.go", "%1"); w != nil {
		t.Errorf("sole holder selected: warning %+v, want nil", w)
	}
	w := routeReservationWarning(scorer, "Fix internal/robot/routing.go", "%2")
	if w == nil || w.SelectedHas || !reflect.DeepEqual(w.Holders, []string{"GreenCastle"}) {
		t.Errorf("other agent selected: warning %+v, want GreenCastle as the holder", w)
	}
	w = routeReservationWarning(scorer, "Update docs/README.md", "%1")
	if w == nil || !w.SelectedHas || !reflect.DeepEqual(w.Holders, []string{"BlueLake", "GreenCastle"}) {
		t.Errorf("shared reservation: warning %+v, want sorted holders [BlueLake GreenCastle] incl. the selected agent", w)
	}
	if w := routeReservationWarning(scorer, "Explain the router", "%2"); w != nil {
		t.Errorf("no files named: warning %+v, want nil", w)
	}
	if w := routeReservationWarning(NewAgentScorer(cfg), "Fix internal/robot/routing.go", "%2"); w != nil {
		t.Errorf("no reservation cache: warning %+v, want nil", w)
	}
}

func TestRoutingPreservesUnsubmittedAndQueuedInput(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("routing fixture requires a POSIX shell")
	}
	previousProcess, previousCwd, previousPath := transcriptUsageForProcess, transcriptUsageForCwd, paneCurrentPath
	t.Cleanup(func() {
		transcriptUsageForProcess, transcriptUsageForCwd, paneCurrentPath = previousProcess, previousCwd, previousPath
	})
	transcriptUsageForProcess = func(string, int) (*ntmctx.TranscriptUsage, bool) { return nil, false }
	transcriptUsageForCwd = func(string, string) (*ntmctx.TranscriptUsage, bool) { return nil, false }
	paneCurrentPath = func(string) (string, bool) { return "", false }

	box := func(rows ...string) string {
		capture := "╭──────────────────────────────────────╮\n"
		for _, row := range rows {
			capture += "│ " + row + " │\n"
		}
		return capture + "╰──────────────────────────────────────╯\n"
	}
	fixture := func(name string) string {
		data, err := os.ReadFile(filepath.Join("..", "agent", "testdata", name))
		if err != nil {
			t.Fatal(err)
		}
		return string(data)
	}
	empty := map[string]string{
		"claude": "❯ \n",
		"codex":  "› \n",
		"grok":   box("❯ "),
		"omp":    fixture("omp_nerd_idle_done.txt"),
	}
	const queued = "❯ \nPress up to edit queued messages\n"
	cases := []struct {
		name, agent, capture, other     string
		firstReason, secondReason, want string
		height                          int
	}{
		{name: "Claude draft", agent: "claude", capture: "❯ Keep this draft\n", firstReason: "unsubmitted input", want: "%42"},
		{name: "wrapped Claude draft", agent: "claude", capture: box("❯ ", "  the draft continues below the marker"), firstReason: "unsubmitted input", want: "%42"},
		{name: "Codex draft", agent: "codex", capture: "› Keep this draft\n", firstReason: "unsubmitted input", want: "%42"},
		{name: "Grok draft", agent: "grok", capture: box("❯ Keep this draft"), firstReason: "unsubmitted input", want: "%42"},
		{name: "Omp draft", agent: "omp", capture: fixture("omp_nerd_draft.txt"), firstReason: "unsubmitted input", want: "%42"},
		{name: "queued follow-up", agent: "claude", capture: queued, firstReason: "queued messages", want: "%42"},
		{name: "all occupied", agent: "claude", capture: "❯ Keep this draft\n", other: queued, firstReason: "unsubmitted input", secondReason: "queued messages"},
		{name: "history above empty composer", agent: "claude", capture: "❯ Previous submitted prompt\nCompleted response\n❯ \n", want: "%41"},
		{name: "Claude placeholder", agent: "claude", capture: "❯ Try \"fix the auth bug\"\n", want: "%41"},
		{name: "Codex placeholder", agent: "codex", capture: "› Ask Codex to do anything\n", want: "%41"},
		{name: "queued footer outside visible pane", agent: "claude", capture: "Press up to edit queued messages\nold output\ncurrent output\n❯ \n", height: 3, want: "%41"},
		{name: "queued footer outside live tail", agent: "claude", capture: "Press up to edit queued messages\n" + strings.Repeat("old output\n", 12) + "❯ \n", want: "%41"},
	}
	const script = `#!/bin/sh
set -eu
case "$1" in
  has-session)
    sess="${3#=}"
    [ -f "$NTM_TEST_ROUTE_COMPOSER_ROOT/list-$sess" ]
    ;;
  list-panes)
    sess="${4#=}"
    cat "$NTM_TEST_ROUTE_COMPOSER_ROOT/list-$sess"
    ;;
  capture-pane)
    [ -f "$NTM_TEST_ROUTE_COMPOSER_ROOT/pane-$3" ] || exit 98
    cat "$NTM_TEST_ROUTE_COMPOSER_ROOT/pane-$3"
    ;;
  *) printf 'unexpected tmux command: %s\n' "$*" >&2; exit 97 ;;
esac
`
	hermeticGlobalConfig(t)
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	t.Setenv("XDG_DATA_HOME", t.TempDir())
	root := t.TempDir()
	binary := filepath.Join(root, "tmux")
	if err := os.WriteFile(binary, []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("NTM_TMUX_BINARY", binary)
	t.Setenv("NTM_TEST_ROUTE_COMPOSER_ROOT", root)
	previousClient := tmux.DefaultClient
	tmux.DefaultClient = tmux.NewClient("")
	t.Cleanup(func() { tmux.DefaultClient = previousClient })

	for i, tc := range cases {
		i, tc := i, tc
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			session := fmt.Sprintf("route-composer-%d", i)
			firstPane := fmt.Sprintf("%%%d", 100+2*i)
			secondPane := fmt.Sprintf("%%%d", 101+2*i)
			height := tc.height
			if height == 0 {
				height = 60
			}
			other := tc.other
			if other == "" {
				other = empty[tc.agent]
			}
			listPayload := fmt.Sprintf(
				"%s_NTM_SEP_1_NTM_SEP_%s__%s_1_NTM_SEP_%s_NTM_SEP_240_NTM_SEP_%d_NTM_SEP_1_NTM_SEP_%d_NTM_SEP_0_NTM_SEP_%s_NTM_SEP__NTM_SEP__NTM_SEP_0\n"+
					"%s_NTM_SEP_2_NTM_SEP_%s__%s_2_NTM_SEP_%s_NTM_SEP_240_NTM_SEP_%d_NTM_SEP_0_NTM_SEP_%d_NTM_SEP_0_NTM_SEP_%s_NTM_SEP__NTM_SEP__NTM_SEP_0\n",
				firstPane, session, tc.agent, tc.agent, height, 1041+2*i, tc.agent,
				secondPane, session, tc.agent, tc.agent, height, 1042+2*i, tc.agent,
			)
			for name, data := range map[string]string{
				"list-" + session:    listPayload,
				"pane-" + firstPane:  tc.capture,
				"pane-" + secondPane: other,
			} {
				if err := os.WriteFile(filepath.Join(root, name), []byte(data), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			wantPane := ""
			switch tc.want {
			case "%41":
				wantPane = firstPane
			case "%42":
				wantPane = secondPane
			}

			// Composer occupancy is a routing constraint even when the caller
			// deliberately permits busy, rate-limited, and error-state agents.
			cfg := config.Default()
			cfg.Routing.ExcludeIfGenerating = false
			cfg.Routing.ExcludeIfRateLimited = false
			cfg.Routing.ExcludeIfErrorState = false
			cfg.Routing.ExcludeContextAbove = 100
			scorer := NewAgentScorerFromConfig(cfg)
			scored, err := scorer.ScoreAgents(session, "")
			if err != nil || len(scored) != 2 {
				t.Fatalf("scored agents = %+v, %v; want both physical panes", scored, err)
			}
			reasons := map[string]string{firstPane: tc.firstReason, secondPane: tc.secondReason}
			wantCandidates := 0
			for _, agent := range scored {
				reason := reasons[agent.PaneID]
				if reason == "" {
					wantCandidates++
				}
				if agent.Excluded != (reason != "") || (reason != "" && !strings.Contains(agent.ExcludeReason, reason)) {
					t.Fatalf("scorer returned %+v, want exclusion reason %q", agent, reason)
				}
			}
			opts := RouteOptions{
				Session: session, Strategy: StrategySticky, LastAgent: firstPane,
				Config: cfg, NoPersist: true,
			}
			output, code := GetRoute(opts)
			if code != 0 || !output.Success || len(output.Candidates) != wantCandidates || len(output.Excluded) != 2-wantCandidates {
				t.Fatalf("robot route = %+v, code %d; want %d candidates", output, code, wantCandidates)
			}
			for _, excluded := range output.Excluded {
				if reason := reasons[excluded.PaneID]; reason == "" || !strings.Contains(excluded.Reason, reason) {
					t.Errorf("robot exclusion = %+v, want reason %q", excluded, reason)
				}
			}
			recommendation, err := GetRouteRecommendation(opts)
			if err != nil {
				t.Fatal(err)
			}
			for surface, rec := range map[string]*RouteRecommendation{"robot": output.Recommendation, "send": recommendation} {
				if wantPane == "" {
					if rec != nil {
						t.Errorf("%s selected an occupied pane: %+v", surface, rec)
					}
				} else if rec == nil || rec.PaneID != wantPane {
					t.Errorf("%s recommendation = %+v, want %s", surface, rec, wantPane)
				}
			}
			if tc.firstReason != "" {
				if err := os.WriteFile(filepath.Join(root, "pane-"+firstPane), []byte(empty[tc.agent]), 0o600); err != nil {
					t.Fatal(err)
				}
				// Reuse the classifier to prove occupancy is refreshed rather
				// than remaining latched after the user clears the composer.
				refreshed, err := scorer.ScoreAgents(session, "")
				if err != nil || len(refreshed) != 2 {
					t.Fatalf("refreshed scores = %+v, %v", refreshed, err)
				}
				for _, agent := range refreshed {
					if agent.PaneID == firstPane && (agent.Excluded || agent.UnsubmittedInput || agent.QueuedMessages) {
						t.Fatalf("cleared composer stayed occupied: %+v", agent)
					}
				}
				recovered, err := GetRouteRecommendation(opts)
				if err != nil || recovered == nil || recovered.PaneID != firstPane {
					t.Fatalf("cleared pane was not selectable: %+v, %v", recovered, err)
				}
			}
		})
	}
}

func TestGetRoute_RelaxProvenanceAndThinkingSelection(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("tmux fixture requires /bin/sh")
	}
	hermeticGlobalConfig(t)
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	t.Setenv("XDG_DATA_HOME", t.TempDir())
	dir := t.TempDir()
	const script = `#!/bin/sh
case "$1" in
  has-session)
    if [ "$3" != "=route-relax" ]; then
      printf "can't find session: %s\n" "$3" >&2
      exit 1
    fi
    ;;
  list-panes)
    printf '%s\n' '%41_NTM_SEP_1_NTM_SEP_route-relax__cc_1_NTM_SEP_claude_NTM_SEP_120_NTM_SEP_40_NTM_SEP_1_NTM_SEP_1041_NTM_SEP_0_NTM_SEP_cc_NTM_SEP__NTM_SEP__NTM_SEP_0'
    ;;
  capture-pane)
    printf '· thinking… (3s)\n'
    ;;
  *)
    printf 'unexpected tmux command: %s\n' "$*" >&2
    exit 97
    ;;
esac
`
	path := filepath.Join(dir, "tmux")
	if err := os.WriteFile(path, []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("NTM_TMUX_BINARY", path)
	previous := tmux.DefaultClient
	tmux.DefaultClient = tmux.NewClient("")
	t.Cleanup(func() { tmux.DefaultClient = previous })

	prevProcess, prevCwd, prevPath := transcriptUsageForProcess, transcriptUsageForCwd, paneCurrentPath
	t.Cleanup(func() {
		transcriptUsageForProcess, transcriptUsageForCwd, paneCurrentPath = prevProcess, prevCwd, prevPath
	})
	paneCurrentPath = func(string) (string, bool) { return "", false }
	transcriptUsageForCwd = func(string, string) (*ntmctx.TranscriptUsage, bool) { return nil, false }
	transcriptUsageForProcess = func(_ string, _ int) (*ntmctx.TranscriptUsage, bool) {
		return &ntmctx.TranscriptUsage{Tokens: 180000, ContextWindow: 200000, UpdatedAt: time.Now()}, true
	}

	cfg := config.Default()
	cfg.Routing.ExcludeContextAbove = 85

	strictOut, strictCode := GetRoute(RouteOptions{
		Session:   "route-relax",
		Strategy:  StrategyLeastLoaded,
		Config:    cfg,
		NoPersist: true,
		Relax:     false,
	})
	if strictCode != 0 || !strictOut.Success {
		t.Fatalf("strict GetRoute = %+v, code %d", strictOut, strictCode)
	}
	if strictOut.Recommendation != nil {
		t.Fatalf("strict GetRoute recommended excluded pane: %+v", strictOut.Recommendation)
	}
	if strictOut.Relaxed || strictOut.RelaxedConstraints == nil || len(strictOut.RelaxedConstraints) != 0 {
		t.Fatalf("strict provenance = relaxed=%v constraints=%#v, want false and []", strictOut.Relaxed, strictOut.RelaxedConstraints)
	}

	relaxedOut, relaxedCode := GetRoute(RouteOptions{
		Session:   "route-relax",
		Strategy:  StrategyLeastLoaded,
		Config:    cfg,
		NoPersist: true,
		Relax:     true,
	})
	if relaxedCode != 0 || !relaxedOut.Success {
		t.Fatalf("relaxed GetRoute = %+v, code %d", relaxedOut, relaxedCode)
	}
	if relaxedOut.Recommendation == nil || relaxedOut.Recommendation.PaneID != "%41" {
		t.Fatalf("relaxed GetRoute recommendation = %+v, want %%41", relaxedOut.Recommendation)
	}
	if !relaxedOut.Relaxed {
		t.Fatal("relaxed GetRoute Relaxed = false, want true")
	}
	if !reflect.DeepEqual(relaxedOut.RelaxedConstraints, []string{"context_threshold", "thinking_state"}) {
		t.Fatalf("RelaxedConstraints = %#v, want [\"context_threshold\", \"thinking_state\"]", relaxedOut.RelaxedConstraints)
	}
	if relaxedOut.OriginalScore != 0 || relaxedOut.RelaxedScore <= 0 {
		t.Fatalf("scores = (orig=%v, relaxed=%v), want (0, >0)", relaxedOut.OriginalScore, relaxedOut.RelaxedScore)
	}
}

func TestGetRoute_RelaxPersistsEvidenceLedger(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("tmux fixture requires /bin/sh")
	}
	if runIsolatedRobotTest(t) {
		return
	}
	hermeticGlobalConfig(t)
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	t.Setenv("XDG_DATA_HOME", t.TempDir())
	dir := t.TempDir()
	const script = `#!/bin/sh
case "$1" in
  has-session)
    if [ "$3" != "=route-relax-ledger" ]; then
      printf "can't find session: %s\n" "$3" >&2
      exit 1
    fi
    ;;
  list-panes)
    printf '%s\n' '%41_NTM_SEP_1_NTM_SEP_route-relax-ledger__cc_1_NTM_SEP_claude_NTM_SEP_120_NTM_SEP_40_NTM_SEP_1_NTM_SEP_1041_NTM_SEP_0_NTM_SEP_cc_NTM_SEP__NTM_SEP__NTM_SEP_0'
    ;;
  capture-pane)
    printf '· thinking… (3s)\n'
    ;;
  *)
    printf 'unexpected tmux command: %s\n' "$*" >&2
    exit 97
    ;;
esac
`
	path := filepath.Join(dir, "tmux")
	if err := os.WriteFile(path, []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("NTM_TMUX_BINARY", path)
	previous := tmux.DefaultClient
	tmux.DefaultClient = tmux.NewClient("")
	t.Cleanup(func() { tmux.DefaultClient = previous })

	prevProcess, prevCwd, prevPath := transcriptUsageForProcess, transcriptUsageForCwd, paneCurrentPath
	t.Cleanup(func() {
		transcriptUsageForProcess, transcriptUsageForCwd, paneCurrentPath = prevProcess, prevCwd, prevPath
	})
	paneCurrentPath = func(string) (string, bool) { return "", false }
	transcriptUsageForCwd = func(string, string) (*ntmctx.TranscriptUsage, bool) { return nil, false }
	transcriptUsageForProcess = func(_ string, _ int) (*ntmctx.TranscriptUsage, bool) {
		return &ntmctx.TranscriptUsage{Tokens: 180000, ContextWindow: 200000, UpdatedAt: time.Now()}, true
	}

	store := openFastRobotStateStore(t, filepath.Join(t.TempDir(), "state.db"))
	t.Cleanup(func() { _ = store.Close() })
	cfg := config.Default()
	cfg.Routing.ExcludeContextAbove = 85

	// NoPersist=true must NOT emit audit_decision_log rows.
	_, code := GetRoute(RouteOptions{
		Session:   "route-relax-ledger",
		Strategy:  StrategyLeastLoaded,
		Config:    cfg,
		NoPersist: true,
		Relax:     true,
		Store:     store,
	})
	if code != 0 {
		t.Fatalf("NoPersist GetRoute code = %d, want 0", code)
	}
	before, err := GetPolicyDecisions(PolicyDecisionsOptions{EntityType: "session", EntityID: "route-relax-ledger", Store: store})
	if err != nil || !before.Success || before.Count != 0 {
		t.Fatalf("after NoPersist GetRoute, decisions = %+v, err=%v, want 0 rows", before, err)
	}

	// Default persisted GetRoute with Relax=true must record an assign_relax
	// AuditDecision with a complete §0.19 EvidenceLedger.
	out, code := GetRoute(RouteOptions{
		Session:  "route-relax-ledger",
		Strategy: StrategyLeastLoaded,
		Config:   cfg,
		Relax:    true,
		Store:    store,
	})
	if code != 0 || !out.Success || !out.Relaxed {
		t.Fatalf("persisted GetRoute = %+v, code=%d, want relaxed success", out, code)
	}

	after, err := GetPolicyDecisions(PolicyDecisionsOptions{EntityType: "session", EntityID: "route-relax-ledger", Store: store})
	if err != nil || !after.Success || after.Count != 1 {
		t.Fatalf("after persisted GetRoute, decisions = %+v, err=%v, want 1 row", after, err)
	}
	dec := after.Decisions[0]
	if dec.DecisionType != "assign_relax" || dec.ActorID != "robot.route" {
		t.Fatalf("decision metadata = %+v, want assign_relax / robot.route", dec)
	}
	if dec.Evidence == nil {
		t.Fatalf("expected non-nil EvidenceLedger on decision %+v", dec)
	}
	if dec.Evidence.SchemaVersion != "evidence_ledger.v1" || dec.Evidence.Action != "relax" || !dec.Evidence.FallbackActive {
		t.Fatalf("unexpected EvidenceLedger header: %+v", dec.Evidence)
	}
	if dec.Evidence.FallbackReason != "context_threshold,thinking_state" {
		t.Fatalf("FallbackReason = %q, want context_threshold,thinking_state", dec.Evidence.FallbackReason)
	}
	if dec.Evidence.TopFeatures["relaxed_score"] <= 0 || dec.Evidence.TopFeatures["relaxed_constraints_count"] != 2 {
		t.Fatalf("TopFeatures = %#v, want positive relaxed_score and count=2", dec.Evidence.TopFeatures)
	}
}
