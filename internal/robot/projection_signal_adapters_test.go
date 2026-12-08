package robot

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/Dicklesworthstone/ntm/internal/alerts"
	"github.com/Dicklesworthstone/ntm/internal/config"
	"github.com/Dicklesworthstone/ntm/internal/integrations/caut"
	"github.com/Dicklesworthstone/ntm/internal/state"
	"github.com/Dicklesworthstone/ntm/internal/tmux"
	"github.com/Dicklesworthstone/ntm/internal/tools"
	"github.com/Dicklesworthstone/ntm/tests/testutil"
)

// The projection refresh registers caut's quota adapter whenever caut is on
// PATH, so the package's refresh tests (some of which keep the developer's
// PATH behind their stand-in tools) ran the real caut (bd-qhhip). Every test
// binary process, isolated children included, starts with no quota source;
// TestRefreshProjectsCautQuotaForInspect restores the production constructor
// and drives it with a stand-in caut.
func init() {
	refreshQuotaAdapter = func(string) *quotaProjectionAdapter { return nil }
}

// projectionAdapterEnv isolates one RefreshNormalizedProjection run: its own
// config file, a PATH holding only bin and the system directories (no real
// br, bv, caut or caam), and Agent Mail pointed at a closed port. tmux is a
// stand-in that refuses every call unless the test supplies a real binary.
func projectionAdapterEnv(t *testing.T, bin, configTOML string) string {
	t.Helper()
	cfgPath := filepath.Join(t.TempDir(), "config.toml")
	if err := os.WriteFile(cfgPath, []byte(configTOML), 0o600); err != nil {
		t.Fatal(err)
	}
	failingTmux := filepath.Join(bin, "tmux")
	if _, err := os.Stat(failingTmux); os.IsNotExist(err) {
		if err := os.WriteFile(failingTmux, []byte("#!/bin/sh\necho 'no server running on test socket' >&2\nexit 1\n"), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("NTM_CONFIG", cfgPath)
	t.Setenv("NTM_TMUX_BINARY", failingTmux)
	t.Setenv("PATH", bin+string(os.PathListSeparator)+"/usr/bin"+string(os.PathListSeparator)+"/bin")
	t.Setenv("AGENT_MAIL_URL", "http://127.0.0.1:1/mcp/") // a closed port
	t.Setenv("AGENT_MAIL_TOKEN", "")
	return cfgPath
}

// refreshProjectionForTest runs the production refresh. A refused tmux census
// is expected where the test supplies no tmux server; any other failure is not.
func refreshProjectionForTest(t *testing.T, store *state.Store, project string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	if err := RefreshNormalizedProjection(ctx, store, project, ""); err != nil && !strings.Contains(err.Error(), "collect tmux projection") {
		t.Fatalf("RefreshNormalizedProjection: %v", err)
	}
}

func installStoreAttentionFeed(t *testing.T, store *state.Store) {
	t.Helper()
	feed := NewAttentionFeed(DefaultAttentionFeedConfig(), WithAttentionStore(store))
	SetAttentionFeed(feed)
	t.Cleanup(func() { ReleaseAttentionFeed(feed) })
}

// bd-x96sn: ntm attention incidents, /api/v1/incidents, snapshot incidents
// and incident attention events all read a store fed only by promoting the
// refresh's active alerts, and no refresh adapter produced any. Through the
// real refresh, a disk_low alert raised by the configured threshold is
// promoted on its third observation (the default repeat rule), stays one
// incident while it persists, even when the same alert is observed from
// another project directory and its message (which names the path) changes,
// and is resolved once the alert clears.
func TestRefreshPromotesActiveAlertsToIncidents(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("tool fixtures require /bin/sh")
	}
	if runIsolatedRobotTest(t) {
		return
	}
	project, otherProject, bin := t.TempDir(), t.TempDir(), t.TempDir()
	cfgPath := projectionAdapterEnv(t, bin, "[alerts]\ndisk_low_threshold_gb = 1000000\nagent_stuck_minutes = 0\n")
	store := newProjectionTestStore(t)
	installStoreAttentionFeed(t, store)

	openIncidents := func() []state.Incident {
		t.Helper()
		// The query `ntm attention incidents list` runs.
		incidents, err := store.ListIncidents(false, 50)
		if err != nil {
			t.Fatal(err)
		}
		return incidents
	}

	refreshProjectionForTest(t, store, project)
	refreshProjectionForTest(t, store, project)
	if got := openIncidents(); len(got) != 0 {
		t.Fatalf("a warning seen twice is below the default promotion rule, got incidents %+v", got)
	}
	refreshProjectionForTest(t, store, project)
	got := openIncidents()
	if len(got) != 1 {
		t.Fatalf("open incidents after the third disk_low observation = %+v, want exactly one", got)
	}
	incident := got[0]
	alertPrefix := "Promoted from alert "
	if incident.Category != string(alerts.AlertDiskLow) || !strings.HasPrefix(incident.Notes, alertPrefix) ||
		!strings.Contains(incident.Title, "Low disk space") || incident.AlertCount != 1 {
		t.Fatalf("promoted incident = %+v, want the disk_low alert's incident", incident)
	}
	snapshotIncidents, err := snapshotIncidentsFromStore(store)
	if err != nil || len(snapshotIncidents) != 1 || snapshotIncidents[0].ID != incident.ID {
		t.Fatalf("snapshot incidents = %+v, %v; want %s", snapshotIncidents, err, incident.ID)
	}
	announcements := func() int {
		t.Helper()
		events, err := store.GetAttentionEventsSince(0, 1000)
		if err != nil {
			t.Fatal(err)
		}
		count := 0
		for _, event := range events {
			if event.Category == string(EventCategoryIncident) && strings.Contains(event.Details, incident.ID) {
				count++
			}
		}
		return count
	}
	if got := announcements(); got != 1 {
		t.Fatalf("incident attention events for %s = %d, want one announcement", incident.ID, got)
	}

	// Still active: the same incident, neither restated as a new occurrence
	// nor re-announced.
	refreshProjectionForTest(t, store, project)
	got = openIncidents()
	if len(got) != 1 || got[0].ID != incident.ID || got[0].AlertCount != 1 {
		t.Fatalf("an ongoing alert must stay one unchanged incident, got %+v", got)
	}
	if got := announcements(); got != 1 {
		t.Fatalf("an ongoing incident was re-announced: %d incident events", got)
	}
	// The same alert observed from another project directory: its message
	// now names that path, but it is still the same alert and incident.
	refreshProjectionForTest(t, store, otherProject)
	got = openIncidents()
	if len(got) != 1 || got[0].ID != incident.ID || got[0].AlertCount != 1 {
		t.Fatalf("a changed alert message opened or restated an incident: %+v", got)
	}

	// The alert clears: its incident resolves.
	if err := os.WriteFile(cfgPath, []byte("[alerts]\ndisk_low_threshold_gb = 0.000001\nagent_stuck_minutes = 0\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	refreshProjectionForTest(t, store, project)
	if got := openIncidents(); len(got) != 0 {
		t.Fatalf("incident stayed open after its alert cleared: %+v", got)
	}
	resolved, err := store.GetIncident(incident.ID)
	if err != nil || resolved == nil || resolved.Status != state.IncidentStatusResolved || !strings.Contains(resolved.Resolution, "cleared") {
		t.Fatalf("cleared incident = %+v, %v; want auto-resolved", resolved, err)
	}
}

// bd-1f1h6: agent_stuck_minutes was copied into the generator config and
// never read. Through the real refresh and the --robot-alerts surface
// (GetAlertsTUI), two Claude panes have had no new output for longer than
// the threshold, per their durable output-change records. The one the
// canonical status detector reads as working (its turn spinner frozen)
// raises agent_stuck. The one sitting at its idle prompt raises nothing:
// waiting for work is NTM's normal state, not a stuck agent. When the
// frozen turn finishes, its alert clears.
//
// The refresh records each pane's baseline; the test then moves each
// record's last-change time ten minutes back instead of waiting ten minutes
// of wall time. Everything else, the tmux server, the captures, the state
// reading and the records themselves, is real.
func TestRefreshRaisesAgentStuckFromDurableOutputRecord(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("requires tmux")
	}
	if runIsolatedRobotTestWithOptions(t, true) {
		return
	}
	testutil.RequireTmux(t)
	realTmux := tmux.BinaryPath()
	testutil.KillTmuxServerAndWait(t, realTmux)
	run := func(args ...string) string {
		t.Helper()
		out, err := exec.Command(realTmux, args...).CombinedOutput()
		if err != nil {
			t.Fatalf("tmux %s: %v: %s", strings.Join(args, " "), err, out)
		}
		return strings.TrimSpace(string(out))
	}
	// Each pane draws one Claude Code frame and then holds it. The working
	// frame's turn ends when the pane receives Enter.
	const (
		session      = "stuckproj"
		workingFrame = `sh -c 'printf "%s\n" "✻ Thinking… (esc to interrupt · 12s)" "❯" "⏵⏵ bypass permissions on"; read line; printf "%s\n" "✻ Cooked for 9s" "❯"; exec sleep 900'`
		idleFrame    = `sh -c 'printf "%s\n" "✻ Cooked for 2s" "❯"; exec sleep 900'`
	)
	run("-u", "-f", "/dev/null", "new-session", "-d", "-s", session, "-x", "120", "-y", "30", workingFrame)
	run("set-option", "-s", "exit-empty", "off")
	working := run("display-message", "-p", "-t", "="+session+":", "#{pane_id}")
	idle := run("split-window", "-t", "="+session+":", "-P", "-F", "#{pane_id}", idleFrame)
	for pane, title := range map[string]string{working: session + "__cc_1", idle: session + "__cc_2"} {
		run("set-option", "-p", "-t", pane, tmux.PaneAgentTypeOption, "claude")
		run("select-pane", "-t", pane, "-T", title)
	}
	waitForPane := func(paneID, what string, ready func(string) bool) {
		t.Helper()
		deadline := time.Now().Add(10 * time.Second)
		for !ready(run("capture-pane", "-p", "-t", paneID)) {
			if time.Now().After(deadline) {
				t.Fatalf("pane %s never showed %s", paneID, what)
			}
			time.Sleep(50 * time.Millisecond)
		}
	}
	waitForPane(working, "its working frame", func(content string) bool { return strings.Contains(content, "esc to interrupt") })
	waitForPane(idle, "its idle frame", func(content string) bool { return strings.Contains(content, "Cooked for 2s") })

	project, bin := t.TempDir(), t.TempDir()
	projectionAdapterEnv(t, bin, "[alerts]\nagent_stuck_minutes = 5\ndisk_low_threshold_gb = 0.000001\n")
	t.Setenv("NTM_TMUX_BINARY", realTmux)
	t.Setenv("HOME", t.TempDir())
	cfg, err := config.LoadMerged(project, config.DefaultPath())
	if err != nil {
		t.Fatal(err)
	}
	store := newProjectionTestStore(t)

	stuckAlerts := func() []TUIAlertInfo {
		t.Helper()
		out, err := GetAlertsTUI(cfg, TUIAlertsOptions{Type: string(alerts.AlertAgentStuck)})
		if err != nil || !out.Success {
			t.Fatalf("GetAlertsTUI = %+v, %v", out, err)
		}
		return out.Alerts
	}

	refreshProjectionForTest(t, store, project)
	if got := stuckAlerts(); len(got) != 0 {
		t.Fatalf("panes first recorded just now are not stuck: %+v", got)
	}

	// As if each pane's current output had first appeared ten minutes ago.
	changedAt := time.Now().UTC().Add(-10 * time.Minute)
	for _, pane := range []string{working, idle} {
		record, err := store.GetWatermark(WatermarkTypeOutputSeq, outputSeqScope(session, pane))
		if err != nil || record == nil || record.LastTs != nil {
			t.Fatalf("refresh left output record %+v, %v for %s; want an unchanged baseline", record, err, pane)
		}
		record.LastCursor++
		record.LastTs = &changedAt
		if err := store.SetWatermark(record); err != nil {
			t.Fatal(err)
		}
	}

	refreshProjectionForTest(t, store, project)
	got := stuckAlerts()
	if len(got) != 1 || got[0].Pane != working || got[0].Session != session || got[0].Severity != string(alerts.SeverityWarning) ||
		!strings.Contains(got[0].Message, "reads as working but has produced no new output for 10 min (threshold 5 min)") {
		t.Fatalf("--robot-alerts agent_stuck = %+v, want exactly one, for the frozen working pane %s (idle pane %s must not alert)", got, working, idle)
	}

	run("send-keys", "-t", working, "Enter")
	waitForPane(working, "its finished turn", func(content string) bool { return strings.Contains(content, "Cooked for 9s") })
	refreshProjectionForTest(t, store, project)
	if got := stuckAlerts(); len(got) != 0 {
		t.Fatalf("agent_stuck survived the turn finishing: %+v", got)
	}
}

// bd-1f1h6: mail_backlog_threshold was never read; the refresh's swarm
// backlog problem used a private 5 and --robot-inspect-coordination a
// hardcoded 5. With seven unread messages, a configured threshold of 6
// reports a backlog on both surfaces and a threshold of 8 on neither.
func TestMailBacklogFollowsConfiguredThreshold(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("tool fixtures require /bin/sh")
	}
	if runIsolatedRobotTest(t) {
		return
	}
	const agentName = "BlueLake"
	const unread = 7
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.Method == http.MethodGet {
			_, _ = w.Write([]byte(`{"status":"ok"}`))
			return
		}
		var req struct {
			ID     any    `json:"id"`
			Method string `json:"method"`
			Params struct {
				Name string `json:"name"`
				URI  string `json:"uri"`
			} `json:"params"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			http.Error(w, "invalid request", http.StatusBadRequest)
			return
		}
		respond := func(result any) {
			_ = json.NewEncoder(w).Encode(map[string]any{"jsonrpc": "2.0", "id": req.ID, "result": result})
		}
		resource := func(result any) {
			text, _ := json.Marshal(result)
			respond(map[string]any{"contents": []map[string]any{{"text": string(text)}}})
		}
		now := time.Now().UTC().Format(time.RFC3339)
		switch {
		case req.Params.Name == "health_check":
			respond(map[string]any{"status": "ok"})
		case req.Method == "resources/read" && strings.HasPrefix(req.Params.URI, "resource://agents/"):
			resource(map[string]any{"agents": []map[string]any{{"id": 1, "name": agentName, "last_active_ts": now}}})
		case req.Params.Name == "fetch_inbox":
			inbox := make([]map[string]any, 0, unread)
			for i := 1; i <= unread; i++ {
				inbox = append(inbox, map[string]any{"id": i, "from": "Peer", "subject": fmt.Sprintf("update %d", i), "importance": "normal", "created_ts": now})
			}
			respond(map[string]any{"result": inbox})
		case req.Method == "resources/read" && strings.HasPrefix(req.Params.URI, "resource://file_reservations/"):
			resource([]any{})
		default:
			_ = json.NewEncoder(w).Encode(map[string]any{"jsonrpc": "2.0", "id": req.ID, "error": map[string]any{"code": -32601, "message": "not served by this test"}})
		}
	}))
	t.Cleanup(server.Close)

	for _, tc := range []struct {
		threshold int
		backlog   bool
	}{
		{threshold: 6, backlog: true},
		{threshold: 8, backlog: false},
	} {
		project, bin := t.TempDir(), t.TempDir()
		projectionAdapterEnv(t, bin, fmt.Sprintf("[agent_mail]\nenabled = true\nurl = %q\n\n[alerts]\nenabled = false\nmail_backlog_threshold = %d\n", server.URL+"/", tc.threshold))
		t.Setenv("AGENT_MAIL_URL", server.URL+"/")
		store := newProjectionTestStore(t)
		installStoreAttentionFeed(t, store)

		refreshProjectionForTest(t, store, project)

		events, err := store.GetAttentionEventsSince(0, 1000)
		if err != nil {
			t.Fatal(err)
		}
		swarmBacklog := false
		for _, event := range events {
			if event.ReasonCode == "coordination:mail:backlog" {
				swarmBacklog = true
			}
		}
		out, err := GetInspectCoordination(InspectCoordinationOptions{AgentName: agentName, ProjectDir: project, Store: store})
		if err != nil || !out.Success {
			t.Fatalf("threshold %d: GetInspectCoordination = %+v, %v", tc.threshold, out, err)
		}
		if out.Detail.Mail.Unread != unread {
			t.Fatalf("threshold %d: projected unread = %d, want %d", tc.threshold, out.Detail.Mail.Unread, unread)
		}
		inspectBacklog := false
		for _, problem := range out.Detail.Problems {
			if problem.Kind == "mail_backlog" {
				inspectBacklog = true
			}
		}
		if swarmBacklog != tc.backlog || inspectBacklog != tc.backlog {
			t.Fatalf("threshold %d with %d unread: refresh backlog=%t inspect backlog=%t, want %t on both",
				tc.threshold, unread, swarmBacklog, inspectBacklog, tc.backlog)
		}
	}
}

// bd-s9y92: the snapshot's quota section and --robot-inspect-quota read
// runtime quota rows that no refresh adapter produced. With caut installed
// (a stand-in answering in caut's v1 contract), the real refresh projects
// caut's per-provider readings, and both surfaces return them. Without caut
// the refresh registers no quota source and reports none degraded.
func TestRefreshProjectsCautQuotaForInspect(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("tool fixtures require /bin/sh")
	}
	if runIsolatedRobotTest(t) {
		return
	}
	// The package's other refresh tests run with no quota source (bd-qhhip);
	// this one exercises the production constructor.
	oldQuotaAdapter := refreshQuotaAdapter
	refreshQuotaAdapter = newQuotaProjectionAdapter
	t.Cleanup(func() { refreshQuotaAdapter = oldQuotaAdapter })
	cache := caut.GetGlobalPoller().GetCache()
	cache.Clear()
	t.Cleanup(cache.Clear)
	cautTool := tools.NewCautAdapter()
	cautTool.InvalidateAvailabilityCache()
	t.Cleanup(cautTool.InvalidateAvailabilityCache)

	// No caut: no quota source, no rows, nothing reported degraded for it.
	project, bare := t.TempDir(), t.TempDir()
	projectionAdapterEnv(t, bare, "[alerts]\nenabled = false\n")
	store := newProjectionTestStore(t)
	refreshProjectionForTest(t, store, project)
	if rows, err := store.ListFreshRuntimeQuota(""); err != nil || len(rows) != 0 {
		t.Fatalf("quota rows without caut = %+v, %v", rows, err)
	}
	if health, err := store.GetSourceHealth("caut"); err != nil || health != nil {
		t.Fatalf("a host without caut must not report a caut source: %+v, %v", health, err)
	}

	bin := t.TempDir()
	script := `#!/bin/sh
if [ "$1" = "--version" ]; then echo "caut 0.6.0"; exit 0; fi
provider=
while [ $# -gt 0 ]; do
  case "$1" in --provider) provider=$2; shift 2 ;; *) shift ;; esac
done
case "$provider" in
  claude) pct=82.5 ;;
  codex) pct=30 ;;
  gemini) printf '{"schemaVersion":"caut.v1","generatedAt":"2026-10-06T00:00:00Z","command":"usage","data":[{"provider":"gemini","source":"cli","usage":{"primary":null,"secondary":{"usedPercent":85,"windowMinutes":10080},"updatedAt":"2026-10-06T00:00:00Z"}}],"errors":[],"meta":{"format":"json","flags":[],"runtime":"cli"}}\n'; exit 0 ;;
  cursor) printf '{"schemaVersion":"caut.v1","generatedAt":"2026-10-06T00:00:00Z","command":"usage","data":[{"provider":"cursor","source":"cli","usage":{"updatedAt":"2026-10-06T00:00:00Z"}}],"errors":[],"meta":{"format":"json","flags":[],"runtime":"cli"}}\n'; exit 0 ;;
  *) printf '{"schemaVersion":"caut.v1","generatedAt":"2026-10-06T00:00:00Z","command":"usage","data":[],"errors":["%s: not configured"],"meta":{"format":"json","flags":[],"runtime":"cli"}}\n' "$provider"; exit 0 ;;
esac
printf '{"schemaVersion":"caut.v1","generatedAt":"2026-10-06T00:00:00Z","command":"usage","data":[{"provider":"%s","source":"cli","usage":{"primary":{"usedPercent":%s,"windowMinutes":300},"updatedAt":"2026-10-06T00:00:00Z"}}],"errors":[],"meta":{"format":"json","flags":[],"runtime":"cli"}}\n' "$provider" "$pct"
`
	if err := os.WriteFile(filepath.Join(bin, "caut"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	projectionAdapterEnv(t, bin, "[alerts]\nenabled = false\n")
	cautTool.InvalidateAvailabilityCache()
	refreshProjectionForTest(t, store, project)

	claude, err := GetInspectQuota(InspectQuotaOptions{QuotaID: "claude/claude", Store: store})
	if err != nil || !claude.Success {
		t.Fatalf("--robot-inspect-quota=claude/claude = %+v, %v", claude, err)
	}
	if d := claude.Detail; !d.UsedPctKnown || d.UsagePercent == nil || *d.UsagePercent != 82.5 || d.Status != "warning" || !d.Projection.Fresh {
		t.Fatalf("claude quota detail = %+v, want caut's fresh 82.5%% as a warning", d)
	}
	codex, err := GetInspectQuota(InspectQuotaOptions{QuotaID: "codex/openai", Store: store})
	if err != nil || !codex.Success {
		t.Fatalf("--robot-inspect-quota=codex/openai = %+v, %v", codex, err)
	}
	if d := codex.Detail; d.Provider != "openai" || d.UsagePercent == nil || *d.UsagePercent != 30 || d.Status != "ok" {
		t.Fatalf("codex quota detail = %+v, want caut's 30%% under openai", d)
	}
	// caut reported gemini with no primary window, only a weekly one, as real
	// caut does for some subscriptions (bd-w9buu). The weekly window is the
	// reading, not 0%.
	gemini, err := GetInspectQuota(InspectQuotaOptions{QuotaID: "gemini/gemini", Store: store})
	if err != nil || !gemini.Success {
		t.Fatalf("--robot-inspect-quota=gemini/gemini = %+v, %v", gemini, err)
	}
	if d := gemini.Detail; !d.UsedPctKnown || d.UsagePercent == nil || *d.UsagePercent != 85 || d.Status != "warning" {
		t.Fatalf("gemini quota detail = %+v, want the weekly window's measured 85%% as a warning", d)
	}
	// caut reported cursor with no window at all. That is no usage
	// percentage, not 0%.
	cursor, err := GetInspectQuota(InspectQuotaOptions{QuotaID: "cursor/cursor", Store: store})
	if err != nil || !cursor.Success {
		t.Fatalf("--robot-inspect-quota=cursor/cursor = %+v, %v", cursor, err)
	}
	if d := cursor.Detail; d.UsedPctKnown || d.UsagePercent != nil || d.Healthy || d.ReasonCode != "quota:unavailable" {
		t.Fatalf("cursor quota detail = %+v, want an unknown (unavailable) percentage, not a measured or healthy 0%%", d)
	}

	output, err := buildProjectionBackedSnapshot(store, config.Default(), PaginationOptions{ProjectDir: project}, newSnapshotOutput(config.Default()), nil, project)
	if err != nil {
		t.Fatalf("buildProjectionBackedSnapshot: %v", err)
	}
	if output.Quota == nil || !output.Quota.Available || len(output.Quota.Accounts) != 4 || output.Quota.Summary == nil ||
		output.Quota.Summary.HealthyAccounts != 1 || output.Quota.Summary.WarningAccounts != 3 {
		t.Fatalf("snapshot quota = %+v, want caut's four providers: openai ok, claude and gemini warning, cursor unavailable", output.Quota)
	}
	if health, err := store.GetSourceHealth("caut"); err != nil || health == nil || !health.Healthy {
		t.Fatalf("caut source health after a successful read = %+v, %v", health, err)
	}
}
