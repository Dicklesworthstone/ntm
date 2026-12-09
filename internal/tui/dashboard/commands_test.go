package dashboard

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	tea "github.com/charmbracelet/bubbletea"

	"github.com/Dicklesworthstone/ntm/internal/agentmail"
	"github.com/Dicklesworthstone/ntm/internal/alerts"
	"github.com/Dicklesworthstone/ntm/internal/bv"
	"github.com/Dicklesworthstone/ntm/internal/cass"
	"github.com/Dicklesworthstone/ntm/internal/config"
	"github.com/Dicklesworthstone/ntm/internal/ensemble"
	"github.com/Dicklesworthstone/ntm/internal/history"
	"github.com/Dicklesworthstone/ntm/internal/robot"
	"github.com/Dicklesworthstone/ntm/internal/tmux"
	"github.com/Dicklesworthstone/ntm/internal/tracker"
	"github.com/Dicklesworthstone/ntm/internal/tui/dashboard/panels"
	"github.com/Dicklesworthstone/ntm/internal/watcher"
)

func TestFetchBeadsCmd_NoBv(t *testing.T) {

	m := newTestModel(120)
	cmd := m.fetchBeadsCmd()

	msg := cmd()
	beadsMsg, ok := msg.(BeadsUpdateMsg)
	if !ok {
		t.Fatalf("expected BeadsUpdateMsg, got %T", msg)
	}

	// When bv is not installed or not available, we expect an error
	// This is the expected behavior for environments without bv
	if beadsMsg.Err == nil {
		// bv might be installed in test environment - verify Summary is valid
		if !beadsMsg.Summary.Available && beadsMsg.Summary.Reason == "" {
			t.Error("expected either error or available summary")
		}
	}
}

func TestFetchAlertsCmd(t *testing.T) {

	m := newTestModel(120)
	cmd := m.fetchAlertsCmd()

	msg := cmd()
	alertsMsg, ok := msg.(AlertsUpdateMsg)
	if !ok {
		t.Fatalf("expected AlertsUpdateMsg, got %T", msg)
	}

	// Should return without panic; Alerts may be nil or empty in test env
	// We just verify the command completes and returns correct message type
	_ = alertsMsg.Alerts
}

func TestFetchAlertsCmd_WithConfig(t *testing.T) {

	m := newTestModel(120)
	// Set a minimal config
	m.cfg = &config.Config{
		Alerts: config.AlertsConfig{
			Enabled:              true,
			AgentStuckMinutes:    15,
			DiskLowThresholdGB:   5.0,
			MailBacklogThreshold: 50,
			BeadStaleHours:       48,
			ResolvedPruneMinutes: 60,
		},
		ProjectsBase: "/tmp",
	}

	cmd := m.fetchAlertsCmd()
	msg := cmd()
	alertsMsg, ok := msg.(AlertsUpdateMsg)
	if !ok {
		t.Fatalf("expected AlertsUpdateMsg, got %T", msg)
	}

	// Should return without panic; Alerts may be nil or empty in test env
	// Config should influence alert checking, but we just verify completion
	_ = alertsMsg.Alerts
}

// The dashboard runs no projection refresh, so its alert generations had no
// per-pane output evidence and could never raise agent_stuck. Its alert
// configuration must carry that evidence from the state store (isolated
// under the package's temporary HOME), durably: a later fetch, with a store
// opened afresh, reads the same record.
func TestDashboardAlertConfigCarriesStuckEvidence(t *testing.T) {
	cfg := config.Default()
	project := t.TempDir()
	pane := tmux.Pane{ID: "%41", Title: "proj__cc_1", Type: tmux.AgentClaude}
	const frame = "✻ Thinking… (esc to interrupt · 12s)\n❯"

	alertCfg, release := dashboardAlertConfig(cfg, project)
	if alertCfg.PaneOutputQuietSince == nil {
		release()
		t.Fatal("the dashboard's alert config carries no output evidence, so it can never judge agent_stuck")
	}
	first, ok := alertCfg.PaneOutputQuietSince("dashproj", pane, frame)
	release()
	if !ok || first.IsZero() {
		t.Fatalf("quiet-since = %v, %v", first, ok)
	}

	alertCfg, release = dashboardAlertConfig(cfg, project)
	defer release()
	again, ok := alertCfg.PaneOutputQuietSince("dashproj", pane, frame)
	if !ok || !again.Equal(first) {
		t.Fatalf("a later fetch read quiet-since %v (ok=%v), want the durable %v", again, ok, first)
	}
	if robot.AlertConfigForProject(cfg, project).PaneOutputQuietSince != nil {
		t.Fatal("AlertConfigForProject is documented as holding no store")
	}
}

func TestFetchAttentionCmd_FeedUnavailable(t *testing.T) {
	lockAttentionFeedForTest(t)

	oldFeed := robot.PeekAttentionFeed()
	robot.SetAttentionFeed(nil)
	t.Cleanup(func() {
		robot.SetAttentionFeed(oldFeed)
	})

	m := newTestModel(200)
	cmd := m.fetchAttentionCmd()
	msg := cmd()

	attentionMsg, ok := msg.(AttentionUpdateMsg)
	if !ok {
		t.Fatalf("expected AttentionUpdateMsg, got %T", msg)
	}
	if attentionMsg.FeedAvailable {
		t.Fatal("expected feedAvailable=false when no feed is initialized")
	}
	if len(attentionMsg.Items) != 0 {
		t.Fatalf("expected no items when feed is unavailable, got %d", len(attentionMsg.Items))
	}
}

func TestFetchAttentionCmd_SortsAndLimitsItems(t *testing.T) {
	lockAttentionFeedForTest(t)

	oldFeed := robot.PeekAttentionFeed()
	feed := robot.NewAttentionFeed(robot.AttentionFeedConfig{
		JournalSize:       64,
		RetentionPeriod:   time.Hour,
		HeartbeatInterval: 0,
	})
	robot.SetAttentionFeed(feed)
	t.Cleanup(func() {
		feed.Stop()
		robot.SetAttentionFeed(oldFeed)
	})

	base := time.Date(2026, 3, 21, 12, 0, 0, 123456789, time.UTC)
	for i := 0; i < 11; i++ {
		feed.Append(robot.AttentionEvent{
			Summary:       "interesting-" + strconv.Itoa(i),
			Ts:            base.Add(time.Duration(i) * time.Minute).Format(time.RFC3339Nano),
			Actionability: robot.ActionabilityInteresting,
			Pane:          1,
		})
	}
	feed.Append(robot.AttentionEvent{
		Summary:       "action-now",
		Ts:            base.Add(30 * time.Minute).Format(time.RFC3339Nano),
		Actionability: robot.ActionabilityActionRequired,
		Pane:          2,
	})

	m := newTestModel(200)
	m.panes = []tmux.Pane{
		{ID: "pane-1", Index: 1, Type: tmux.AgentClaude},
		{ID: "pane-2", Index: 2, Type: tmux.AgentCodex},
	}

	cmd := m.fetchAttentionCmd()
	msg := cmd()

	attentionMsg, ok := msg.(AttentionUpdateMsg)
	if !ok {
		t.Fatalf("expected AttentionUpdateMsg, got %T", msg)
	}
	if !attentionMsg.FeedAvailable {
		t.Fatal("expected feedAvailable=true with initialized feed")
	}
	if got := len(attentionMsg.Items); got != attentionPanelMaxItems {
		t.Fatalf("expected %d items after trimming, got %d", attentionPanelMaxItems, got)
	}
	if attentionMsg.Items[0].Summary != "action-now" {
		t.Fatalf("expected action-required item first, got %q", attentionMsg.Items[0].Summary)
	}
	if attentionMsg.Items[0].SourceAgent != "Codex" {
		t.Fatalf("expected pane-derived source agent, got %q", attentionMsg.Items[0].SourceAgent)
	}
	if attentionMsg.Items[1].Summary != "interesting-10" {
		t.Fatalf("expected newest interesting item next, got %q", attentionMsg.Items[1].Summary)
	}
	if attentionMsg.Items[len(attentionMsg.Items)-1].Summary != "interesting-2" {
		t.Fatalf("expected oldest retained interesting item last, got %q", attentionMsg.Items[len(attentionMsg.Items)-1].Summary)
	}
}

func TestFetchMetricsCmd_NoPanes(t *testing.T) {

	m := newTestModel(120)
	m.panes = nil // No panes

	cmd := m.fetchMetricsCmd()
	msg := cmd()
	metricsMsg, ok := msg.(MetricsUpdateMsg)
	if !ok {
		t.Fatalf("expected MetricsUpdateMsg, got %T", msg)
	}

	// With no panes, metrics should be empty
	if metricsMsg.Data.Coverage != nil || metricsMsg.Data.Redundancy != nil || metricsMsg.Data.Velocity != nil || metricsMsg.Data.Conflicts != nil {
		t.Error("expected empty metrics data with no panes")
	}
}

func TestLoadSpawnState_ExpiresCompletedStateAfterGracePeriod(t *testing.T) {

	projectDir := t.TempDir()
	path := filepath.Join(projectDir, ".ntm", "spawn-state.json")
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatalf("MkdirAll() error = %v", err)
	}

	state := spawnState{
		BatchID:        "batch-test",
		StartedAt:      time.Now().Add(-time.Minute),
		StaggerSeconds: 60,
		TotalAgents:    1,
		CompletedAt:    time.Now().Add(-(spawnStateCompletionGracePeriod + time.Second)),
	}
	data, err := json.Marshal(state)
	if err != nil {
		t.Fatalf("json.Marshal() error = %v", err)
	}
	if err := os.WriteFile(path, data, 0o644); err != nil {
		t.Fatalf("WriteFile() error = %v", err)
	}

	loaded, err := loadSpawnState(projectDir)
	if err != nil {
		t.Fatalf("loadSpawnState() error = %v", err)
	}
	if loaded != nil {
		t.Fatalf("loadSpawnState() = %#v, want nil for expired state", loaded)
	}
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatalf("expected expired spawn state file to be removed, stat err = %v", err)
	}
}

func TestNewDashboardAddAgentsCommand_ValidatesSession(t *testing.T) {

	cmd, err := newDashboardAddAgentsCommand(context.Background(), "/tmp/project", "proj", panels.SpawnWizardResult{
		CCCount: 1,
	})
	if err != nil {
		t.Fatalf("newDashboardAddAgentsCommand(valid) error = %v", err)
	}
	if !filepath.IsAbs(cmd.Path) {
		t.Fatalf("cmd.Path = %q, want absolute path", cmd.Path)
	}
	if got, want := cmd.Dir, filepath.Clean("/tmp/project"); got != want {
		t.Fatalf("cmd.Dir = %q, want %q", got, want)
	}
	if _, err := newDashboardAddAgentsCommand(context.Background(), "/tmp/project", "bad:name", panels.SpawnWizardResult{
		CCCount: 1,
	}); err == nil {
		t.Fatal("expected invalid session name to be rejected")
	}
}

func TestNewDashboardAddAgentsCommand_MultiHarnessFlags(t *testing.T) {
	t.Parallel()

	t.Run("grok omp and oc only", func(t *testing.T) {
		cmd, err := newDashboardAddAgentsCommand(context.Background(), "/tmp/project", "proj", panels.SpawnWizardResult{
			GrokCount: 2,
			OmpCount:  1,
			OcCount:   3,
		})
		if err != nil {
			t.Fatalf("newDashboardAddAgentsCommand(multi-harness) error = %v", err)
		}
		wantArgs := []string{"add", "proj", "--grok=2", "--omp=1", "--oc=3"}
		if got := cmd.Args[1:]; !slices.Equal(got, wantArgs) {
			t.Fatalf("cmd.Args[1:] = %v, want %v", got, wantArgs)
		}
	})

	t.Run("all seven harnesses in deterministic order", func(t *testing.T) {
		cmd, err := newDashboardAddAgentsCommand(context.Background(), "/tmp/project", "proj", panels.SpawnWizardResult{
			CCCount:   1,
			CodCount:  2,
			GmiCount:  3,
			AgyCount:  4,
			GrokCount: 5,
			OmpCount:  6,
			OcCount:   7,
		})
		if err != nil {
			t.Fatalf("newDashboardAddAgentsCommand(all-7) error = %v", err)
		}
		wantArgs := []string{"add", "proj", "--cc=1", "--cod=2", "--gmi=3", "--agy=4", "--grok=5", "--omp=6", "--oc=7"}
		if got := cmd.Args[1:]; !slices.Equal(got, wantArgs) {
			t.Fatalf("cmd.Args[1:] = %v, want %v", got, wantArgs)
		}
	})

	t.Run("all zero counts rejected", func(t *testing.T) {
		if _, err := newDashboardAddAgentsCommand(context.Background(), "/tmp/project", "proj", panels.SpawnWizardResult{}); err == nil {
			t.Fatal("expected empty SpawnWizardResult to be rejected")
		}
	})
}

func TestDashboardEditorTokensSafe_RejectsPositionalArgs(t *testing.T) {

	if !dashboardEditorTokensSafe([]string{"code", "-w"}) {
		t.Fatal("expected simple editor tokens to be allowed")
	}
	if dashboardEditorTokensSafe([]string{"vim", "bad;arg"}) {
		t.Fatal("expected metacharacter token to be rejected")
	}
}

func TestResolveDashboardEditorPreset_FallsBackForUnknownOrUnsafeEditor(t *testing.T) {

	if got := resolveDashboardEditorPreset("code --wait"); got != dashboardEditorPresetVSCode {
		t.Fatalf("resolveDashboardEditorPreset(code) = %v, want %v", got, dashboardEditorPresetVSCode)
	}

	if got := resolveDashboardEditorPreset("./bin/editor"); got != dashboardEditorPresetVi {
		t.Fatalf("resolveDashboardEditorPreset(relative) = %v, want %v", got, dashboardEditorPresetVi)
	}

	if got := resolveDashboardEditorPreset("vim;rm -rf /"); got != dashboardEditorPresetVi {
		t.Fatalf("resolveDashboardEditorPreset(unsafe) = %v, want %v", got, dashboardEditorPresetVi)
	}
}

func TestFetchMetricsCmd_SkipsUserPanes(t *testing.T) {

	m := newTestModel(120)
	m.panes = []tmux.Pane{
		{ID: "user-pane", Type: tmux.AgentUser, Title: "user"},
	}

	cmd := m.fetchMetricsCmd()
	msg := cmd()
	metricsMsg, ok := msg.(MetricsUpdateMsg)
	if !ok {
		t.Fatalf("expected MetricsUpdateMsg, got %T", msg)
	}

	// User panes should be skipped (no metrics computed here)
	if metricsMsg.Data.Coverage != nil || metricsMsg.Data.Redundancy != nil || metricsMsg.Data.Velocity != nil || metricsMsg.Data.Conflicts != nil {
		t.Error("expected no metrics with user panes only")
	}
}

func TestFetchHistoryCmd(t *testing.T) {

	m := newTestModel(120)
	cmd := m.fetchHistoryCmd()

	msg := cmd()
	historyMsg, ok := msg.(HistoryUpdateMsg)
	if !ok {
		t.Fatalf("expected HistoryUpdateMsg, got %T", msg)
	}

	// Should return entries or an error (if history file doesn't exist)
	// We don't expect a panic either way
	_ = historyMsg
}

func TestFetchCASSContextCmd_NoCass(t *testing.T) {
	// Hide host cass binary so this test deterministically exercises the
	// no-cass path instead of running a 30s query against the developer index.
	t.Setenv("PATH", t.TempDir())

	m := newTestModel(120)
	m.session = "test-session"
	cmd := m.fetchCASSContextCmd()

	msg := cmd()
	cassMsg, ok := msg.(CASSContextMsg)
	if !ok {
		t.Fatalf("expected CASSContextMsg, got %T", msg)
	}
	if cassMsg.Err == nil {
		t.Fatalf("expected error when cass is not installed, got nil (hits=%d)", len(cassMsg.Hits))
	}
}

func TestFetchAttentionCmdParsesRFC3339NanoAndSorts(t *testing.T) {
	lockAttentionFeedForTest(t)

	oldFeed := robot.GetAttentionFeed()
	t.Cleanup(func() {
		robot.SetAttentionFeed(oldFeed)
	})

	feed := robot.NewAttentionFeed(robot.AttentionFeedConfig{
		JournalSize:       16,
		RetentionPeriod:   time.Hour,
		HeartbeatInterval: 0,
	})
	feed.Append(robot.AttentionEvent{
		Ts:            "2026-03-21T07:00:00.123456Z",
		Summary:       "interesting but older",
		Actionability: robot.ActionabilityInteresting,
		Pane:          3,
		Details:       map[string]any{"agent_type": "codex"},
	})
	feed.Append(robot.AttentionEvent{
		Ts:            "2026-03-21T07:01:00.654321Z",
		Summary:       "action required newer",
		Actionability: robot.ActionabilityActionRequired,
		Pane:          1,
		Details:       map[string]any{"agent_type": "claude"},
	})
	feed.Append(robot.AttentionEvent{
		Ts:            "2026-03-21T07:02:00Z",
		Summary:       "background noise",
		Actionability: robot.ActionabilityBackground,
		Pane:          9,
	})
	robot.SetAttentionFeed(feed)

	m := newTestModel(120)
	m.panes = []tmux.Pane{
		{ID: "pane-1", Index: 1, Type: tmux.AgentClaude},
		{ID: "pane-3", Index: 3, Type: tmux.AgentCodex},
	}
	msg := m.fetchAttentionCmd()()
	update, ok := msg.(AttentionUpdateMsg)
	if !ok {
		t.Fatalf("expected AttentionUpdateMsg, got %T", msg)
	}
	if !update.FeedAvailable {
		t.Fatal("expected attention feed to be available")
	}
	if len(update.Items) != 2 {
		t.Fatalf("expected 2 actionable items, got %d", len(update.Items))
	}
	if update.Items[0].Summary != "action required newer" {
		t.Fatalf("first item = %q, want action-required item first", update.Items[0].Summary)
	}
	if update.Items[0].Timestamp.IsZero() || update.Items[1].Timestamp.IsZero() {
		t.Fatal("expected timestamps to parse successfully")
	}
	if update.Items[0].SourceAgent != "Claude" || update.Items[1].SourceAgent != "Codex" {
		t.Fatalf("unexpected source agents: %+v", update.Items)
	}
}

func TestFetchAttentionCmdReturnsTopTenNewestActionableItems(t *testing.T) {
	lockAttentionFeedForTest(t)

	oldFeed := robot.GetAttentionFeed()
	t.Cleanup(func() {
		robot.SetAttentionFeed(oldFeed)
	})

	feed := robot.NewAttentionFeed(robot.AttentionFeedConfig{
		JournalSize:       32,
		RetentionPeriod:   time.Hour,
		HeartbeatInterval: 0,
	})
	for i := 0; i < 12; i++ {
		feed.Append(robot.AttentionEvent{
			Ts:            time.Date(2026, 3, 21, 7, i, 0, 0, time.UTC).Format(time.RFC3339Nano),
			Summary:       fmt.Sprintf("item-%02d", i),
			Actionability: robot.ActionabilityInteresting,
			Pane:          i + 1,
		})
	}
	robot.SetAttentionFeed(feed)

	m := newTestModel(120)
	msg := m.fetchAttentionCmd()()
	update, ok := msg.(AttentionUpdateMsg)
	if !ok {
		t.Fatalf("expected AttentionUpdateMsg, got %T", msg)
	}
	if len(update.Items) != attentionPanelMaxItems {
		t.Fatalf("expected %d attention items, got %d", attentionPanelMaxItems, len(update.Items))
	}
	if update.Items[0].Summary != "item-11" {
		t.Fatalf("first item = %q, want newest actionable item", update.Items[0].Summary)
	}
	if update.Items[len(update.Items)-1].Summary != "item-02" {
		t.Fatalf("last item = %q, want oldest retained actionable item", update.Items[len(update.Items)-1].Summary)
	}
}

func TestFetchAttentionCmdRetainsRequestedCursorOutsideTopWindow(t *testing.T) {
	lockAttentionFeedForTest(t)

	oldFeed := robot.GetAttentionFeed()
	t.Cleanup(func() {
		robot.SetAttentionFeed(oldFeed)
	})

	feed := robot.NewAttentionFeed(robot.AttentionFeedConfig{
		JournalSize:       32,
		RetentionPeriod:   time.Hour,
		HeartbeatInterval: 0,
	})
	var targetCursor int64
	for i := 0; i < 12; i++ {
		event := feed.Append(robot.AttentionEvent{
			Ts:            time.Date(2026, 3, 21, 7, i, 0, 0, time.UTC).Format(time.RFC3339Nano),
			Summary:       fmt.Sprintf("item-%02d", i),
			Actionability: robot.ActionabilityInteresting,
			Pane:          i + 1,
		})
		if i == 0 {
			targetCursor = event.Cursor
		}
	}
	robot.SetAttentionFeed(feed)

	m := newTestModel(120)
	m.requestedAttentionCursor = targetCursor
	msg := m.fetchAttentionCmd()()
	update, ok := msg.(AttentionUpdateMsg)
	if !ok {
		t.Fatalf("expected AttentionUpdateMsg, got %T", msg)
	}
	if len(update.Items) != attentionPanelMaxItems {
		t.Fatalf("expected %d attention items, got %d", attentionPanelMaxItems, len(update.Items))
	}
	found := false
	for _, item := range update.Items {
		if item.Cursor == targetCursor {
			found = true
			break
		}
	}
	if !found {
		t.Fatalf("expected requested cursor %d to be retained in the trimmed attention window", targetCursor)
	}
}

func TestFetchAttentionCmdRetainsRequestedCursorOutsideReplayWindow(t *testing.T) {
	lockAttentionFeedForTest(t)

	oldFeed := robot.GetAttentionFeed()
	t.Cleanup(func() {
		robot.SetAttentionFeed(oldFeed)
	})

	feed := robot.NewAttentionFeed(robot.AttentionFeedConfig{
		JournalSize:       128,
		RetentionPeriod:   time.Hour,
		HeartbeatInterval: 0,
	})
	target := feed.Append(robot.AttentionEvent{
		Ts:            time.Date(2026, 3, 21, 6, 0, 0, 0, time.UTC).Format(time.RFC3339Nano),
		Summary:       "wake-human",
		Actionability: robot.ActionabilityActionRequired,
		Pane:          1,
	})
	for i := 0; i < attentionPanelReplayHint+5; i++ {
		feed.Append(robot.AttentionEvent{
			Ts:            time.Date(2026, 3, 21, 7, i, 0, 0, time.UTC).Format(time.RFC3339Nano),
			Summary:       fmt.Sprintf("background-%02d", i),
			Actionability: robot.ActionabilityBackground,
			Pane:          2,
		})
	}
	robot.SetAttentionFeed(feed)

	m := newTestModel(120)
	m.requestedAttentionCursor = target.Cursor
	msg := m.fetchAttentionCmd()()
	update, ok := msg.(AttentionUpdateMsg)
	if !ok {
		t.Fatalf("expected AttentionUpdateMsg, got %T", msg)
	}
	if len(update.Items) != 1 {
		t.Fatalf("expected only the requested actionable item to survive, got %d items", len(update.Items))
	}
	if got := update.Items[0].Cursor; got != target.Cursor {
		t.Fatalf("cursor = %d, want %d", got, target.Cursor)
	}
}

// writeDashboardForceReleasePolicy pins automation.force_release in a
// hermetic HOME so dashboard conflict-action tests exercise a chosen policy
// verdict (bd-2y2on) instead of inheriting ~/.ntm/policy.yaml.
func writeDashboardForceReleasePolicy(t *testing.T, value string) {
	t.Helper()
	home := t.TempDir()
	t.Setenv("HOME", home)
	dir := filepath.Join(home, ".ntm")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatalf("mkdir hermetic .ntm: %v", err)
	}
	yaml := fmt.Sprintf("version: 1\nautomation:\n  force_release: %s\n", value)
	if err := os.WriteFile(filepath.Join(dir, "policy.yaml"), []byte(yaml), 0o644); err != nil {
		t.Fatalf("write policy: %v", err)
	}
}

// TestHandleConflictAction_ForceBlockedByPolicy: bd-2y2on — the dashboard's
// force action must honor automation.force_release. Under the default
// ("approval") policy it fails closed, pointing at the gated CLI workflow,
// and never touches Agent Mail.
func TestHandleConflictAction_ForceBlockedByPolicy(t *testing.T) {
	// Hermetic empty HOME: LoadOrDefault falls back to the default policy,
	// whose force_release is "approval".
	t.Setenv("HOME", t.TempDir())

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		t.Error("policy gate bypassed: Agent Mail was contacted")
		w.WriteHeader(http.StatusBadRequest)
	}))
	defer server.Close()
	t.Setenv("AGENT_MAIL_URL", server.URL+"/")

	model := &Model{session: "sess", projectDir: "/tmp/ntm"}
	err := model.handleConflictAction(watcher.FileConflict{
		Path:                 "internal/robot/attention_feed.go",
		RequestorAgent:       "worker-a",
		HolderReservationIDs: []int{42},
	}, watcher.ConflictActionForce)
	if err == nil {
		t.Fatal("force action should be blocked under the default approval policy")
	}
	if !strings.Contains(err.Error(), "automation.force_release=approval") {
		t.Fatalf("error should name the policy setting, got %q", err.Error())
	}
}

func TestHandleConflictAction_ForceRegistersDashboardAgent(t *testing.T) {
	writeDashboardForceReleasePolicy(t, "auto")

	var (
		mu    sync.Mutex
		calls []string
	)

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req map[string]any
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			t.Fatalf("decode request: %v", err)
		}

		params, _ := req["params"].(map[string]any)
		toolName, _ := params["name"].(string)
		args, _ := params["arguments"].(map[string]any)

		mu.Lock()
		calls = append(calls, toolName)
		mu.Unlock()

		var result any
		switch toolName {
		case "register_agent":
			result = agentmail.Agent{
				ID:      1,
				Name:    "sess_dashboard",
				Program: "ntm-dashboard",
				Model:   "local",
			}
		case "force_release_file_reservation":
			if args["agent_name"] != "sess_dashboard" {
				t.Fatalf("force_release agent_name = %#v, want sess_dashboard", args["agent_name"])
			}
			result = agentmail.ForceReleaseResult{
				Success:        true,
				PreviousHolder: "holder-a",
				PathPattern:    "internal/robot/attention_feed.go",
				Notified:       true,
			}
		default:
			w.WriteHeader(http.StatusBadRequest)
			return
		}

		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"jsonrpc": "2.0",
			"id":      req["id"],
			"result":  result,
		})
	}))
	defer server.Close()

	t.Setenv("AGENT_MAIL_URL", server.URL+"/")

	model := &Model{
		session:    "sess",
		projectDir: "/tmp/ntm",
	}

	err := model.handleConflictAction(watcher.FileConflict{
		Path:                 "internal/robot/attention_feed.go",
		RequestorAgent:       "worker-a",
		HolderReservationIDs: []int{42},
	}, watcher.ConflictActionForce)
	if err != nil {
		t.Fatalf("handleConflictAction(force) error: %v", err)
	}

	mu.Lock()
	gotCalls := append([]string(nil), calls...)
	mu.Unlock()

	wantCalls := []string{"register_agent", "force_release_file_reservation"}
	if !slices.Equal(gotCalls, wantCalls) {
		t.Fatalf("tool call order = %v, want %v", gotCalls, wantCalls)
	}
}

// Test that commands return tea.Cmd (not nil)
func TestCommandsReturnTeaCmd(t *testing.T) {

	m := newTestModel(120)

	tests := []struct {
		name string
		cmd  func() tea.Cmd
	}{
		{"fetchBeadsCmd", func() tea.Cmd { return m.fetchBeadsCmd() }},
		{"fetchAlertsCmd", func() tea.Cmd { return m.fetchAlertsCmd() }},
		{"fetchMetricsCmd", func() tea.Cmd { return m.fetchMetricsCmd() }},
		{"fetchHistoryCmd", func() tea.Cmd { return m.fetchHistoryCmd() }},
		{"fetchFileChangesCmd", func() tea.Cmd { return m.fetchFileChangesCmd() }},
		{"fetchCASSContextCmd", func() tea.Cmd { return m.fetchCASSContextCmd() }},
		{"fetchTimelineCmd", func() tea.Cmd { return m.fetchTimelineCmd() }},
	}

	for _, tc := range tests {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			cmd := tc.cmd()
			if cmd == nil {
				t.Errorf("%s returned nil tea.Cmd", tc.name)
			}
		})
	}
}

// Test message types are correct
func TestMessageTypes(t *testing.T) {

	// Verify message types can be created and have expected fields
	t.Run("BeadsUpdateMsg", func(t *testing.T) {
		msg := BeadsUpdateMsg{
			Ready: []bv.BeadPreview{{ID: "task-1", Title: "Task 1"}, {ID: "task-2", Title: "Task 2"}},
		}
		if len(msg.Ready) != 2 {
			t.Errorf("expected 2 ready items, got %d", len(msg.Ready))
		}
	})

	t.Run("AlertsUpdateMsg", func(t *testing.T) {
		msg := AlertsUpdateMsg{
			Alerts: []alerts.Alert{
				{Type: alerts.AlertAgentStuck, Message: "test"},
			},
		}
		if len(msg.Alerts) != 1 {
			t.Errorf("expected 1 alert, got %d", len(msg.Alerts))
		}
	})

	t.Run("MetricsUpdateMsg", func(t *testing.T) {
		msg := MetricsUpdateMsg{
			Data: panels.MetricsData{
				Coverage: &ensemble.CoverageReport{Overall: 0.5},
			},
		}
		if msg.Data.Coverage == nil {
			t.Error("expected coverage report to be set")
		}
	})

	t.Run("HistoryUpdateMsg", func(t *testing.T) {
		msg := HistoryUpdateMsg{
			Entries: []history.HistoryEntry{
				{ID: "abc123", Prompt: "test prompt"},
			},
		}
		if len(msg.Entries) != 1 {
			t.Errorf("expected 1 entry, got %d", len(msg.Entries))
		}
	})

	t.Run("FileChangeMsg", func(t *testing.T) {
		msg := FileChangeMsg{
			Changes: []tracker.RecordedFileChange{
				{
					Timestamp: time.Now(),
					Session:   "test",
					Change:    tracker.FileChange{Path: "/tmp/file.go"},
				},
			},
		}
		if len(msg.Changes) != 1 {
			t.Errorf("expected 1 change, got %d", len(msg.Changes))
		}
	})

	t.Run("CASSContextMsg", func(t *testing.T) {
		msg := CASSContextMsg{
			Hits: []cass.SearchHit{
				{Title: "test hit", Score: 0.9},
			},
		}
		if len(msg.Hits) != 1 {
			t.Errorf("expected 1 hit, got %d", len(msg.Hits))
		}
	})
}

// Test error handling in messages
func TestMessageErrorHandling(t *testing.T) {

	t.Run("BeadsUpdateMsg_WithError", func(t *testing.T) {
		msg := BeadsUpdateMsg{
			Err: errors.New("test error"),
		}
		// Error type check
		if msg.Err == nil {
			t.Error("expected error to be set")
		}
	})

	t.Run("HistoryUpdateMsg_WithError", func(t *testing.T) {
		msg := HistoryUpdateMsg{
			Err: errors.New("test error"),
		}
		if msg.Err == nil {
			t.Error("expected error to be set")
		}
	})

	t.Run("CASSContextMsg_WithError", func(t *testing.T) {
		msg := CASSContextMsg{
			Err: errors.New("test error"),
		}
		if msg.Err == nil {
			t.Error("expected error to be set")
		}
	})
}

func TestFetchMetricsCmdComputesRealEnsembleMetrics(t *testing.T) {
	tmpDir := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", tmpDir)
	t.Setenv("XDG_DATA_HOME", tmpDir)
	t.Setenv("HOME", tmpDir)
	ensemble.CloseDefaultStateStore()
	t.Cleanup(ensemble.CloseDefaultStateStore)

	outA := filepath.Join(tmpDir, "deductive.json")
	outB := filepath.Join(tmpDir, "inductive.json")
	payloadA := `{"mode_id":"deductive","thesis":"Use strict schemas for API safety","top_findings":[{"finding":"Missing schema validation allows malformed writes","impact":"high","confidence":0.9}],"risks":[],"recommendations":[{"recommendation":"Enforce strict schema checks","priority":"high"}],"confidence":0.9}`
	payloadB := `{"mode_id":"inductive","thesis":"Avoid strict schemas to move faster","top_findings":[{"finding":"Observed fast iteration without strict schema checks","impact":"medium","confidence":0.8}],"risks":[],"recommendations":[{"recommendation":"Skip strict schema validation during prototyping","priority":"medium"}],"confidence":0.8}`
	if err := os.WriteFile(outA, []byte(payloadA), 0o600); err != nil {
		t.Fatalf("write outA: %v", err)
	}
	if err := os.WriteFile(outB, []byte(payloadB), 0o600); err != nil {
		t.Fatalf("write outB: %v", err)
	}

	const sessionName = "dash-metrics-real-session"
	now := time.Now().UTC()
	sess := &ensemble.EnsembleSession{
		SessionName:       sessionName,
		Question:          "Should API writes enforce strict schemas?",
		Status:            ensemble.EnsembleComplete,
		SynthesisStrategy: ensemble.StrategyManual,
		CreatedAt:         now,
		Assignments: []ensemble.ModeAssignment{
			{ModeID: "deductive", PaneName: "%1", AgentType: "cc", Status: ensemble.AssignmentDone, OutputPath: outA, AssignedAt: now},
			{ModeID: "inductive", PaneName: "%2", AgentType: "cod", Status: ensemble.AssignmentDone, OutputPath: outB, AssignedAt: now},
		},
	}
	if err := ensemble.SaveSession(sessionName, sess); err != nil {
		t.Fatalf("SaveSession: %v", err)
	}

	m := New(sessionName, tmpDir)
	cmd := m.fetchMetricsCmd()
	msg, ok := cmd().(MetricsUpdateMsg)
	if !ok {
		t.Fatalf("fetchMetricsCmd returned %T, want MetricsUpdateMsg", msg)
	}
	if msg.Err != nil {
		t.Fatalf("fetchMetricsCmd returned err: %v", msg.Err)
	}
	if msg.Data.Coverage == nil || msg.Data.Coverage.Overall <= 0 {
		t.Fatalf("expected non-empty Coverage report, got %+v", msg.Data.Coverage)
	}
	if msg.Data.Velocity == nil || len(msg.Data.Velocity.PerMode) != 2 || msg.Data.Velocity.Overall <= 0 {
		t.Fatalf("expected Velocity report for 2 modes, got %+v", msg.Data.Velocity)
	}
	if msg.Data.Redundancy == nil || len(msg.Data.Redundancy.PairwiseScores) == 0 {
		t.Fatalf("expected Redundancy analysis for 2 modes, got %+v", msg.Data.Redundancy)
	}
	if msg.Data.Conflicts == nil || msg.Data.Conflicts.Source != "disagreement_auditor" {
		t.Fatalf("expected ConflictDensity from disagreement_auditor, got %+v", msg.Data.Conflicts)
	}
}

func TestResolveDashboardEditorSpec_PreservesAllowlistedBinaries(t *testing.T) {
	cases := []struct {
		editor   string
		wantBin  string
		wantArgs []string
	}{
		{"nvim", "nvim", nil},
		{"/usr/local/bin/cursor --wait", "cursor", []string{"-w"}},
		{"subl", "subl", []string{"-w"}},
		{"zed", "zed", []string{"--wait"}},
		{"hx", "hx", nil},
		{"nano", "nano", nil},
		{"vim;rm -rf /", "vi", nil},
		{"./custom-editor", "vi", nil},
	}
	for _, tc := range cases {
		bin, args := resolveDashboardEditorSpec(tc.editor)
		if bin != tc.wantBin || len(args) != len(tc.wantArgs) || (len(args) > 0 && args[0] != tc.wantArgs[0]) {
			t.Errorf("resolveDashboardEditorSpec(%q) = (%q, %v), want (%q, %v)", tc.editor, bin, args, tc.wantBin, tc.wantArgs)
		}
	}
}

func TestNewDashboardAddAgentsCommand_SupportsAll12Harnesses(t *testing.T) {
	cmd, err := newDashboardAddAgentsCommand(context.Background(), t.TempDir(), "myproj", panels.SpawnWizardResult{
		CCCount:       1,
		PiCount:       2,
		CursorCount:   1,
		WindsurfCount: 1,
		AiderCount:    1,
		OllamaCount:   1,
	})
	if err != nil {
		t.Fatalf("newDashboardAddAgentsCommand error = %v", err)
	}
	joined := strings.Join(cmd.Args, " ")
	for _, want := range []string{"--cc=1", "--pi=2", "--cursor=1", "--windsurf=1", "--aider=1", "--ollama=1"} {
		if !strings.Contains(joined, want) {
			t.Errorf("cmd.Args %q missing %q", joined, want)
		}
	}
}
