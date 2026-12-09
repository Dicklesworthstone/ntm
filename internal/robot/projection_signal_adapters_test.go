package robot

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Dicklesworthstone/ntm/internal/alerts"
	"github.com/Dicklesworthstone/ntm/internal/config"
	"github.com/Dicklesworthstone/ntm/internal/integrations/caut"
	"github.com/Dicklesworthstone/ntm/internal/robot/adapters"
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
	// The judgement reads the pane's quiet-time record (outputQuietScope).
	changedAt := time.Now().UTC().Add(-10 * time.Minute)
	for _, pane := range []string{working, idle} {
		record, err := store.GetWatermark(WatermarkTypeOutputSeq, outputQuietScope(session, pane))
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
  codex) printf '{"schemaVersion":"caut.v1","generatedAt":"2026-10-06T00:00:00Z","command":"usage","data":[{"provider":"codex","source":"oauth","usage":{"ordinaryUsageAllowed":true,"secondary":{"usedPercent":85,"windowMinutes":10080},"updatedAt":"2026-10-06T00:00:00Z"}}],"errors":[],"meta":{"format":"json","flags":[],"runtime":"cli"}}\n'; exit 0 ;;
  gemini) printf '{"schemaVersion":"caut.v1","generatedAt":"2026-10-06T00:00:00Z","command":"usage","data":[{"provider":"gemini","source":"oauth","usage":{"primary":{"usedPercent":30},"secondary":{"usedPercent":0},"tertiary":{"usedPercent":100},"updatedAt":"2026-10-06T00:00:00Z"}}],"errors":[],"meta":{"format":"json","flags":[],"runtime":"cli"}}\n'; exit 0 ;;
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
	// caut reported codex with no primary window, only a weekly one, as real
	// caut does for some subscriptions (bd-w9buu). The weekly window is the
	// reading, not 0%.
	if d := codex.Detail; d.Provider != "openai" || !d.UsedPctKnown || d.UsagePercent == nil || *d.UsagePercent != 85 || d.Status != "warning" {
		t.Fatalf("codex quota detail = %+v, want the weekly window's measured 85%% under openai as a warning", d)
	}
	// caut's gemini slots are model buckets (Pro, Flash, Flash-Lite). The Pro
	// bucket is the reading; a spent Flash-Lite bucket is not the account at
	// 100%.
	gemini, err := GetInspectQuota(InspectQuotaOptions{QuotaID: "gemini/gemini", Store: store})
	if err != nil || !gemini.Success {
		t.Fatalf("--robot-inspect-quota=gemini/gemini = %+v, %v", gemini, err)
	}
	if d := gemini.Detail; !d.UsedPctKnown || d.UsagePercent == nil || *d.UsagePercent != 30 || d.Status != "ok" {
		t.Fatalf("gemini quota detail = %+v, want the Pro bucket's 30%% as ok, not the spent Flash-Lite bucket", d)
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
		t.Fatalf("snapshot quota = %+v, want caut's four providers: gemini ok, claude and openai warning, cursor unavailable", output.Quota)
	}
	if health, err := store.GetSourceHealth("caut"); err != nil || health == nil || !health.Healthy {
		t.Fatalf("caut source health after a successful read = %+v, %v", health, err)
	}
}

// Each CLI robot command refreshes the projection in a process of its own,
// with an empty alert tracker, sharing only the state store. These carry one
// such refresh into a new test process (runRefreshProcess).
const (
	refreshProcessEnv        = "NTM_TEST_REFRESH_PROCESS"
	refreshProcessStoreEnv   = "NTM_TEST_REFRESH_PROCESS_STORE"
	refreshProcessProjectEnv = "NTM_TEST_REFRESH_PROCESS_PROJECT"
)

// refreshProcessChild is the child side of runRefreshProcess: in a process
// started by it, it runs one production refresh against the shared store and
// reports true.
func refreshProcessChild(t *testing.T) bool {
	t.Helper()
	if os.Getenv(refreshProcessEnv) == "" {
		return false
	}
	store := openFastRobotStateStore(t, os.Getenv(refreshProcessStoreEnv))
	t.Cleanup(func() { _ = store.Close() })
	installStoreAttentionFeed(t, store)
	refreshProjectionForTest(t, store, os.Getenv(refreshProcessProjectEnv))
	return true
}

// runRefreshProcess runs one production refresh of project, against the
// state store at storePath, in a new process of the current test binary, as
// a CLI robot command does.
func runRefreshProcess(t *testing.T, storePath, project string) {
	t.Helper()
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	cmd := exec.CommandContext(t.Context(), exe, "-test.run="+isolatedRobotTestRunPattern(t.Name()), "-test.v")
	cmd.Env = append(os.Environ(), refreshProcessEnv+"=1", refreshProcessStoreEnv+"="+storePath, refreshProcessProjectEnv+"="+project)
	cmd.WaitDelay = 5 * time.Second
	out, err := cmd.CombinedOutput()
	if err != nil || !strings.Contains(string(out), "--- PASS: "+t.Name()+" ") {
		t.Fatalf("refresh process failed: %v\n%s", err, out)
	}
}

// incidentAnnouncements counts the incident attention events naming id.
func incidentAnnouncements(t *testing.T, store *state.Store, id string) int {
	t.Helper()
	events, err := store.GetAttentionEventsSince(0, 1000)
	if err != nil {
		t.Fatal(err)
	}
	count := 0
	for _, event := range events {
		if event.Category == string(EventCategoryIncident) && strings.Contains(event.Details, id) {
			count++
		}
	}
	return count
}

func openIncidentsForTest(t *testing.T, store *state.Store) []state.Incident {
	t.Helper()
	incidents, err := store.ListIncidents(false, 50)
	if err != nil {
		t.Fatal(err)
	}
	return incidents
}

// An ntm serve process (a long-lived tracker) and CLI robot commands (a fresh
// tracker each) refresh the same project. serve promotes the disk_low warning
// on its third observation. A CLI refresh with a fresh tracker used not to
// (Count 1), and its empty incident set overwrote the shared baseline, so the
// next serve refresh announced the same ongoing incident again. And once the
// alert cleared, a CLI refresh, whose tracker had never seen it active, could
// not resolve the incident: it stayed open forever.
func TestIncidentSurvivesInterleavedServeAndCLIRefreshes(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("tool fixtures require /bin/sh")
	}
	if refreshProcessChild(t) {
		return
	}
	if runIsolatedRobotTest(t) {
		return
	}
	project, bin := t.TempDir(), t.TempDir()
	cfgPath := projectionAdapterEnv(t, bin, "[alerts]\ndisk_low_threshold_gb = 1000000\nagent_stuck_minutes = 0\n")
	storePath := filepath.Join(t.TempDir(), "state.db")
	store := openFastRobotStateStore(t, storePath)
	t.Cleanup(func() { _ = store.Close() })
	installStoreAttentionFeed(t, store)
	serve := func() { refreshProjectionForTest(t, store, project) } // this long-lived process
	cli := func() { runRefreshProcess(t, storePath, project) }

	serve()
	serve()
	serve()
	got := openIncidentsForTest(t, store)
	if len(got) != 1 || got[0].Category != string(alerts.AlertDiskLow) {
		t.Fatalf("open incidents after serve's third disk_low observation = %+v, want one", got)
	}
	incident := got[0]
	if n := incidentAnnouncements(t, store, incident.ID); n != 1 {
		t.Fatalf("incident %s announced %d times, want once", incident.ID, n)
	}

	for i, refresh := range []func(){cli, serve, cli, serve} {
		refresh()
		if got := openIncidentsForTest(t, store); len(got) != 1 || got[0].ID != incident.ID || got[0].AlertCount != incident.AlertCount {
			t.Errorf("refresh %d: the ongoing alert must stay the one unchanged incident %s, got %+v", i, incident.ID, got)
		}
	}
	if n := incidentAnnouncements(t, store, incident.ID); n != 1 {
		t.Errorf("the ongoing incident %s was re-announced across serve and CLI refreshes: %d announcements, want 1", incident.ID, n)
	}

	// The alert clears, and the first refresh to see it is a CLI process.
	if err := os.WriteFile(cfgPath, []byte("[alerts]\ndisk_low_threshold_gb = 0.000001\nagent_stuck_minutes = 0\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	cli()
	if got := openIncidentsForTest(t, store); len(got) != 0 {
		t.Errorf("a CLI refresh that checked the disk and found it fine left the incident open: %+v", got)
	}
	if resolved, err := store.GetIncident(incident.ID); err != nil || resolved == nil || resolved.Status != state.IncidentStatusResolved || !strings.Contains(resolved.Resolution, "cleared") {
		t.Errorf("incident after its alert cleared = %+v, %v; want auto-resolved", resolved, err)
	}
}

// On a host that never runs ntm serve, every refresh starts with an empty
// alert tracker, so a warning's count never passed 1 and no warning ever
// became an incident. Counted from the occurrence record the processes
// share, the third CLI observation promotes it, and later ones keep the same
// incident without announcing it again.
func TestWarningPromotesAcrossCLIOnlyRefreshes(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("tool fixtures require /bin/sh")
	}
	if refreshProcessChild(t) {
		return
	}
	if runIsolatedRobotTest(t) {
		return
	}
	project, bin := t.TempDir(), t.TempDir()
	projectionAdapterEnv(t, bin, "[alerts]\ndisk_low_threshold_gb = 1000000\nagent_stuck_minutes = 0\n")
	storePath := filepath.Join(t.TempDir(), "state.db")
	store := openFastRobotStateStore(t, storePath)
	t.Cleanup(func() { _ = store.Close() })

	runRefreshProcess(t, storePath, project)
	runRefreshProcess(t, storePath, project)
	if got := openIncidentsForTest(t, store); len(got) != 0 {
		t.Fatalf("a warning seen twice is below the default promotion rule, got %+v", got)
	}
	runRefreshProcess(t, storePath, project)
	got := openIncidentsForTest(t, store)
	if len(got) != 1 || got[0].Category != string(alerts.AlertDiskLow) {
		t.Fatalf("open incidents after three CLI observations of disk_low = %+v, want one", got)
	}
	runRefreshProcess(t, storePath, project)
	if again := openIncidentsForTest(t, store); len(again) != 1 || again[0].ID != got[0].ID {
		t.Fatalf("a fourth observation changed the incident: %+v", again)
	}
	if n := incidentAnnouncements(t, store, got[0].ID); n != 1 {
		t.Fatalf("incident %s announced %d times, want once", got[0].ID, n)
	}
}

// The review's case: a CLI process promotes a host-wide agent alert (here a
// codex pane printing a fatal error, critical, so promoted on first sight) to
// an incident, and the pane then goes away. A later CLI process never saw the
// alert active, so its tracker had nothing to resolve and the incident stayed
// open forever. The second refresh here is even for another project, so the
// first project's occurrence record cannot help: the proof is that the
// generation listed the tmux server's panes and the alert was not among them.
func TestHostWideIncidentResolvesInAFreshProcess(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("requires tmux")
	}
	if refreshProcessChild(t) {
		return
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
	const session = "crashproj"
	run("-u", "-f", "/dev/null", "new-session", "-d", "-s", session, "-x", "120", "-y", "30", `sh -c 'printf "%s\n" "fatal: crashed badly"; exec sleep 900'`)
	run("set-option", "-s", "exit-empty", "off")
	failing := run("display-message", "-p", "-t", "="+session+":", "#{pane_id}")
	healthy := run("split-window", "-t", "="+session+":", "-P", "-F", "#{pane_id}", `sh -c 'printf "%s\n" "waiting for work"; exec sleep 900'`)
	for pane, title := range map[string]string{failing: session + "__cod_1", healthy: session + "__cod_2"} {
		run("set-option", "-p", "-t", pane, tmux.PaneAgentTypeOption, "codex")
		run("select-pane", "-t", pane, "-T", title)
	}
	deadline := time.Now().Add(10 * time.Second)
	for !strings.Contains(run("capture-pane", "-p", "-t", failing), "fatal: crashed badly") {
		if time.Now().After(deadline) {
			t.Fatal("the failing pane never printed its error")
		}
		time.Sleep(50 * time.Millisecond)
	}

	project, otherProject, bin := t.TempDir(), t.TempDir(), t.TempDir()
	projectionAdapterEnv(t, bin, "[alerts]\nagent_stuck_minutes = 0\ndisk_low_threshold_gb = 0.000001\n")
	t.Setenv("NTM_TMUX_BINARY", realTmux)
	t.Setenv("HOME", t.TempDir())
	storePath := filepath.Join(t.TempDir(), "state.db")
	store := openFastRobotStateStore(t, storePath)
	t.Cleanup(func() { _ = store.Close() })

	runRefreshProcess(t, storePath, project)
	got := openIncidentsForTest(t, store)
	if len(got) != 1 || got[0].Category != string(alerts.AlertAgentError) || got[0].Severity != state.SeverityCritical {
		t.Fatalf("open incidents after the fatal pane was seen = %+v, want one critical agent_error incident", got)
	}
	incident := got[0]

	run("kill-pane", "-t", failing)
	runRefreshProcess(t, storePath, otherProject)
	if open := openIncidentsForTest(t, store); len(open) != 0 {
		t.Errorf("the failing pane is gone and a fresh process checked every pane, yet the incident stays open: %+v", open)
	}
	if resolved, err := store.GetIncident(incident.ID); err != nil || resolved == nil || resolved.Status != state.IncidentStatusResolved {
		t.Errorf("incident after its pane went away = %+v, %v; want auto-resolved", resolved, err)
	}
}

// Project B's settings raise agent_stuck and context_warning for one pane and
// its refresh promotes them, with an agent_error on the same session. Project
// A's settings (agent_stuck_minutes = 0, a higher context_warning_threshold)
// never raise either. A's refresh checked the session's panes, which proves
// the agent_error gone, but nothing about alerts A's settings cannot raise:
// resolving B's incidents there made B promote and announce them again on
// its next refresh, every time.
func TestAnotherProjectsSettingsLeaveItsConfiguredIncidentsOpen(t *testing.T) {
	t.Parallel()
	store := newProjectionTestStore(t)
	raisedAt := time.Now().UTC().Add(-time.Hour)
	item := func(alertType alerts.AlertType, severity string) adapters.AlertItem {
		return adapters.AlertItem{
			ID:         "settings-" + string(alertType),
			Type:       string(alertType),
			Severity:   severity,
			Message:    string(alertType) + " on proj__cc_4",
			Session:    "proj",
			Pane:       "%4",
			Count:      5,
			CreatedAt:  adapters.FormatTimestamp(raisedAt),
			UpdatedAt:  adapters.FormatTimestamp(raisedAt),
			DurationMs: time.Hour.Milliseconds(),
			AutoClears: true,
		}
	}
	projectB := &adapters.AggregatedSignals{
		CollectedAt: raisedAt,
		Alerts: &adapters.AlertsSection{
			Active: []adapters.AlertItem{
				item(alerts.AlertAgentStuck, "warning"),
				item(alerts.AlertContextWarning, "warning"),
				item(alerts.AlertAgentError, "critical"),
			},
			Coverage: alerts.NewCoverage(alerts.Config{Enabled: true, AgentStuckMinutes: 5, ContextWarningThreshold: 75}, nil),
		},
	}
	projectB.Incidents = adapters.PromoteAlerts(projectB.Alerts.Active)
	if len(projectB.Incidents) != 3 {
		t.Fatalf("project B promoted %+v, want its three alerts", projectB.Incidents)
	}
	if err := persistNormalizedIncidents(store, projectB); err != nil {
		t.Fatal(err)
	}
	if open := openIncidentsForTest(t, store); len(open) != 3 {
		t.Fatalf("open incidents after project B's refresh = %+v, want 3", open)
	}

	// Project A's generation listed the session's panes and raised nothing.
	projectA := &adapters.AggregatedSignals{
		CollectedAt: time.Now().UTC().Add(time.Minute),
		Alerts: &adapters.AlertsSection{
			Active:   []adapters.AlertItem{},
			Coverage: alerts.NewCoverage(alerts.Config{Enabled: true, AgentStuckMinutes: 0, ContextWarningThreshold: 90}, nil),
		},
		Incidents: []adapters.IncidentItem{},
	}
	if err := persistNormalizedIncidents(store, projectA); err != nil {
		t.Fatal(err)
	}
	open := map[string]bool{}
	for _, incident := range openIncidentsForTest(t, store) {
		open[incident.Category] = true
	}
	for _, alertType := range []alerts.AlertType{alerts.AlertAgentStuck, alerts.AlertContextWarning} {
		if !open[string(alertType)] {
			t.Errorf("project A's refresh, whose settings cannot raise %s, resolved project B's ongoing %s incident", alertType, alertType)
		}
	}
	if open[string(alerts.AlertAgentError)] {
		t.Error("project A's refresh checked the session's panes and saw no error, yet the host-wide agent_error incident stays open")
	}
}

// --robot-status and --robot-snapshot used to run a second full alert
// generation (every pane captured again, br and bv again) right after their
// own refresh had run one. The status read must reuse the refresh's.
func TestStatusAlertReadReusesTheRefreshGeneration(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("tool fixtures require /bin/sh")
	}
	if runIsolatedRobotTest(t) {
		return
	}
	project, bin := t.TempDir(), t.TempDir()
	projectionAdapterEnv(t, bin, "[alerts]\ndisk_low_threshold_gb = 1000000\nagent_stuck_minutes = 0\n")
	store := newProjectionTestStore(t)
	refreshProjectionForTest(t, store, project)
	if _, err := GetStatusWithOptions(PaginationOptions{ProjectDir: project, Store: store}); err != nil {
		t.Fatalf("GetStatusWithOptions: %v", err)
	}
	generations := 0
	for _, alert := range alerts.GetGlobalTracker().GetActive() {
		if alert.Type == alerts.AlertDiskLow {
			generations = alert.Count // the tracker counts every generation that re-detected it
		}
	}
	if generations != 1 {
		t.Fatalf("refresh plus --robot-status ran %d alert generations, want the refresh's one", generations)
	}
}

// A running Claude turn redraws its spinner glyph and elapsed-time counter on
// every frame, so a turn frozen on a stalled stream changed the pane's output
// record on every capture and never accrued quiet time for agent_stuck.
func TestPaneQuietTimeIgnoresTurnAnimation(t *testing.T) {
	t.Parallel()
	store := newProjectionTestStore(t)
	quietSince := paneOutputQuietSince(store)
	pane := tmux.Pane{ID: "%7", Title: "proj__cc_1", Type: tmux.AgentClaude}
	frame := func(glyph, elapsed, tokens string) string {
		return "Reading internal/robot/robot_projection.go\n" + glyph + " Crunching… (" + elapsed + " · ↓ " + tokens + " tokens · esc to interrupt)\n❯\n⏵⏵ bypass permissions on"
	}
	first, ok := quietSince("proj", pane, frame("✻", "12s", "1.2k"))
	if !ok {
		t.Fatal("no output record")
	}
	time.Sleep(1100 * time.Millisecond)
	for _, animated := range []string{frame("✶", "13s", "1.2k"), frame("✳", "1m 14s", "1.2k"), frame("·", "4m 51s", "1.2k")} {
		since, ok := quietSince("proj", pane, animated)
		if !ok || !since.Equal(first) {
			t.Fatalf("a spinner and timer redraw moved the quiet time from %v to %v (ok=%v)", first, since, ok)
		}
	}
	// Streamed tokens are progress.
	if since, ok := quietSince("proj", pane, frame("✢", "5m 2s", "1.9k")); !ok || !since.After(first) {
		t.Fatalf("a moving token count left the quiet time at %v (first %v)", since, first)
	}
}

// foldAlertOccurrences is the persisted counterpart of the tracker's update:
// a re-detected alert counts once more from its earliest sighting; one whose
// source this generation could not check is kept and restored, uncounted;
// one whose source was checked is reported cleared and dropped; and an event
// alert absent from this process proves nothing and is not kept.
func TestFoldAlertOccurrencesFollowsCoverage(t *testing.T) {
	t.Parallel()
	now := time.Now().UTC().Truncate(time.Second)
	earlier := now.Add(-40 * time.Minute)
	recorded := func(alertType alerts.AlertType, session string, count int) alertOccurrence {
		return alertOccurrence{
			Alert:     adapters.AlertItem{ID: string(alertType) + ":" + session, Type: string(alertType), Session: session, Severity: "warning"},
			FirstSeen: earlier, LastSeen: earlier, Count: count,
		}
	}
	previous := map[string]alertOccurrence{
		"disk_low:":             recorded(alerts.AlertDiskLow, "", 2),
		"agent_error:busy":      recorded(alerts.AlertAgentError, "busy", 5),
		"agent_crashed:gone":    recorded(alerts.AlertAgentCrashed, "gone", 1),
		"rotation_failed:proj":  recorded(alerts.AlertRotationFailed, "proj", 1),
		"agent_stuck:unchecked": recorded(alerts.AlertAgentStuck, "unchecked", 3),
	}
	section := &adapters.AlertsSection{
		Active: []adapters.AlertItem{
			{ID: "disk_low:", Type: string(alerts.AlertDiskLow), Severity: "warning", Count: 1, CreatedAt: adapters.FormatTimestamp(now)},
			{ID: "disk_low:new", Type: string(alerts.AlertDiskLow), Severity: "warning", Count: 1, CreatedAt: adapters.FormatTimestamp(now)},
		},
		// The busy session's panes and the stuck family went unchecked.
		Coverage: alerts.NewCoverage(alerts.Config{Enabled: true}, []string{"agents:busy", "agent_stuck"}),
	}
	next, active, cleared := foldAlertOccurrences(previous, section, now)

	if got := next["disk_low:"]; got.Count != 3 || !got.FirstSeen.Equal(earlier) {
		t.Errorf("re-detected alert = %+v, want count 3 from its first sighting", got)
	}
	if got := next["disk_low:new"]; got.Count != 1 || !got.FirstSeen.Equal(now) {
		t.Errorf("new alert = %+v, want count 1 from now", got)
	}
	for _, id := range []string{"agent_error:busy", "agent_stuck:unchecked"} {
		if got := next[id]; got.Count != previous[id].Count {
			t.Errorf("unchecked alert %s = %+v, want it kept with its count", id, got)
		}
	}
	if _, kept := next["agent_crashed:gone"]; kept || !slices.Equal(cleared, []string{"agent_crashed:gone"}) {
		t.Errorf("cleared = %v (kept=%v), want exactly the checked-and-absent agent_crashed:gone", cleared, kept)
	}
	if _, kept := next["rotation_failed:proj"]; kept || slices.Contains(cleared, "rotation_failed:proj") {
		t.Error("an event alert absent from this process was kept or reported cleared")
	}
	byID := map[string]adapters.AlertItem{}
	for _, item := range active {
		byID[item.ID] = item
	}
	if len(byID) != 4 || byID["agent_error:busy"].Count != 5 || byID["disk_low:"].DurationMs != (40*time.Minute).Milliseconds() {
		t.Errorf("restated active alerts = %+v; want the two detected plus the two unchecked, counts and durations from the record", active)
	}
}

// outputQuietContentHash drops only a live turn line's animation: Codex's
// braille spinner and timer too, but never real output, a moving token count,
// or the turn ending.
func TestOutputQuietContentHashDropsOnlyTurnAnimation(t *testing.T) {
	t.Parallel()
	codex := func(glyph, elapsed string) string {
		return "› Refactor the auth layer\n" + glyph + " Working (" + elapsed + " • esc to interrupt)\n› Ask Codex to do anything"
	}
	if outputQuietContentHash(codex("⠋", "8s")) != outputQuietContentHash(codex("⠙", "1m 9s")) ||
		outputQuietContentHash(codex("•", "8s")) != outputQuietContentHash(codex("◐", "2h 1m")) {
		t.Fatal("a Codex spinner and timer redraw changed the quiet hash")
	}
	base := "✻ Thinking… (esc to interrupt · 12s)\n❯"
	for name, changed := range map[string]string{
		"new output":     "ran go test in 12s\n" + base,
		"turn ended":     "✻ Cooked for 12s\n❯",
		"turn line text": strings.Replace(base, "Thinking", "Thinking about it", 1),
	} {
		if outputQuietContentHash(changed) == outputQuietContentHash(base) {
			t.Errorf("%s left the quiet hash unchanged", name)
		}
	}
	// Outside a live turn line, a duration is output like any other.
	if outputQuietContentHash("build took 12s\n❯") == outputQuietContentHash("build took 14s\n❯") {
		t.Fatal("a duration outside the turn line was ignored")
	}
}

// R1-3: the quiet hash dropped the timer from any "<word>… (" line, so a
// Claude tool's own running line ("⎿  Running… (2m 3s)") read as animation,
// and a turn running a build or test that printed nothing for
// agent_stuck_minutes raised agent_stuck. Only the turn-status line, the one
// carrying the interrupt or cancel hint, is animation: a running tool's
// ticking timer is progress. Gemini's turn-status line ("(esc to cancel,
// 12s)", internal/agent's Gemini working shape) is animation like Claude's.
func TestQuietHashKeepsRunningToolTimers(t *testing.T) {
	t.Parallel()
	claudeTool := func(tool, turn string) string {
		return "● Bash(go test ./...)\n  ⎿  " + tool + "\n\n✻ Germinating… (" + turn + " · ↓ 1.2k tokens · esc to interrupt)\n❯\n⏵⏵ bypass permissions on"
	}
	if outputQuietContentHash(claudeTool("Running… (2m 3s)", "2m 9s")) == outputQuietContentHash(claudeTool("Running… (2m 4s)", "2m 10s")) {
		t.Error("a running Claude tool's ticking timer left the quiet hash unchanged")
	}
	// The same frame with only the turn-status line redrawn is quiet.
	if outputQuietContentHash(claudeTool("Running… (2m 3s)", "2m 9s")) != outputQuietContentHash(claudeTool("Running… (2m 3s)", "2m 10s")) {
		t.Error("the turn-status line's timer changed the quiet hash")
	}
	// A Bash tool's timeout-budget line (a scrubbed real capture,
	// internal/agent's TestClaudeTimeoutBudgetAnnotationIsNotError).
	budget := func(elapsed string) string {
		return "  ⎿  === all_simple_paths_mark_ab\n     (" + elapsed + " · timeout 9m 30s)\n✻ Germinating… (5m 56s · esc to interrupt)\n❯"
	}
	if outputQuietContentHash(budget("2m 9s")) == outputQuietContentHash(budget("2m 10s")) {
		t.Error("a Bash tool's elapsed-time budget line left the quiet hash unchanged")
	}

	gemini := func(glyph, elapsed string) string {
		return "I'll trace the failing import.\n" + glyph + " Thinking... (esc to cancel, " + elapsed + ")\n> Type your message or @path/to/file"
	}
	if outputQuietContentHash(gemini("⠋", "12s")) != outputQuietContentHash(gemini("⠙", "1m 2s")) {
		t.Error("a Gemini spinner and timer redraw changed the quiet hash")
	}
	if outputQuietContentHash(gemini("⠋", "12s")) == outputQuietContentHash(strings.Replace(gemini("⠋", "12s"), "Thinking...", "Reading files...", 1)) {
		t.Error("a new Gemini thought left the quiet hash unchanged")
	}
}

// syncBuffer is a goroutine-safe log sink.
type syncBuffer struct {
	mu  sync.Mutex
	buf strings.Builder
}

func (b *syncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *syncBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

// The refresh's alert generation and tmux census pass its deadline (and
// their collection budget) into tmux calls. Once a budget ended mid-scan,
// the in-flight calls and every call the scan still issued failed with
// context.DeadlineExceeded, which tmux's circuit breaker counts as a sick
// server; five opened the process-wide breaker for 10s, so the command the
// refresh ran for was refused ("tmux circuit breaker open" for
// --robot-diff=<session>). On a loaded host with many panes a refresh's
// budget routinely ends mid-scan. An NTM-imposed budget is not evidence
// about tmux: after such a refresh the breaker must stay closed.
func TestRefreshBudgetEndingMidScanLeavesTmuxBreakerClosed(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("tool fixtures require /bin/sh")
	}
	if runIsolatedRobotTest(t) {
		return
	}
	project, bin := t.TempDir(), t.TempDir()
	// Three sessions of five Claude panes; every capture hangs, so both the
	// alert scan and the census are mid-capture when their budget ends.
	const sep = tmux.FieldSeparator
	fakeTmux := "#!/bin/sh\n" +
		"panes() {\n  for j in 1 2 3 4 5; do\n" +
		"    printf '%s%%%s" + sep + "%s" + sep + "s%s__cc_%s" + sep + "claude" + sep + "120" + sep + "30" + sep + "1" + sep + "999999" + sep + "0" + sep + "cc" + sep + sep + sep + "0" + sep + "[]\\n' \"$2\" \"$1$j\" \"$j\" \"$1\" \"$j\"\n" +
		"  done\n}\n" +
		"case \"$1\" in\n" +
		"  list-sessions) for i in 1 2 3; do printf 's%s" + sep + "1" + sep + "0" + sep + "1700000000" + sep + "/tmp\\n' \"$i\"; done ;;\n" +
		"  list-panes)\n    case \"$*\" in\n" +
		"      *' -a '*) for i in 1 2 3; do panes \"$i\" \"s${i}" + sep + "\"; done ;;\n" +
		"      *'=s1'*) panes 1 '' ;;\n      *'=s2'*) panes 2 '' ;;\n      *'=s3'*) panes 3 '' ;;\n" +
		"    esac ;;\n" +
		"  capture-pane) exec sleep 30 ;;\n" +
		"  display-message) echo /tmp ;;\n" +
		"esac\nexit 0\n"
	if err := os.WriteFile(filepath.Join(bin, "tmux"), []byte(fakeTmux), 0o700); err != nil {
		t.Fatal(err)
	}
	projectionAdapterEnv(t, bin, "[alerts]\nagent_stuck_minutes = 0\n")
	sessions, err := tmux.ListSessionsContext(t.Context())
	if err != nil || len(sessions) != 3 {
		t.Fatalf("stand-in tmux listed %+v, %v; want three sessions", sessions, err)
	}
	if panes, err := tmux.GetAllPanesContext(t.Context()); err != nil || len(panes["s2"]) != 5 {
		t.Fatalf("stand-in tmux listed panes %+v, %v; want five per session", panes, err)
	}

	logs := &syncBuffer{}
	previous := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(logs, &slog.HandlerOptions{Level: slog.LevelWarn})))
	t.Cleanup(func() { slog.SetDefault(previous) })

	store := newProjectionTestStore(t)
	ctx, cancel := context.WithTimeout(t.Context(), 4*time.Second)
	defer cancel()
	started := time.Now()
	_ = RefreshNormalizedProjection(ctx, store, project, "")
	// Stragglers the refresh stopped waiting for (the census past its grace)
	// finish their killed calls within exec's WaitDelay.
	time.Sleep(time.Until(started.Add(9 * time.Second)))

	if strings.Contains(logs.String(), "tmux circuit breaker opened") {
		t.Errorf("a refresh whose budget ended mid-scan opened the tmux circuit breaker:\n%s", logs.String())
	}
	// The command the refresh ran for then asks tmux about its session.
	if _, err := tmux.ListSessionsContext(t.Context()); errors.Is(err, tmux.ErrCircuitOpen) {
		t.Errorf("after the refresh, the command's own tmux call was refused: %v", err)
	}
}

// The other half of the contract: under a budget converted by
// alerts.DeadlineAsCancel, a call's own timeout still expires as a deadline,
// so a genuinely wedged tmux still opens the breaker.
func TestWedgedTmuxStillOpensBreakerUnderABudget(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("tool fixtures require /bin/sh")
	}
	if runIsolatedRobotTest(t) {
		return
	}
	bin := t.TempDir()
	if err := os.WriteFile(filepath.Join(bin, "tmux"), []byte("#!/bin/sh\ncase \"$1\" in\n  capture-pane) exec sleep 30 ;;\nesac\nexit 0\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	projectionAdapterEnv(t, bin, "")
	logs := &syncBuffer{}
	previous := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(logs, &slog.HandlerOptions{Level: slog.LevelWarn})))
	t.Cleanup(func() { slog.SetDefault(previous) })

	budget, cancelBudget := context.WithTimeout(t.Context(), time.Hour)
	defer cancelBudget()
	tmuxCtx, stop := alerts.DeadlineAsCancel(budget)
	defer stop()
	for range 5 {
		callCtx, cancel := context.WithTimeout(tmuxCtx, 200*time.Millisecond)
		_, err := tmux.CaptureForStatusDetectionContext(callCtx, "%1")
		cancel()
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("a wedged capture under its own timeout returned %v, want the deadline", err)
		}
	}
	if !strings.Contains(logs.String(), "tmux circuit breaker opened") {
		t.Fatalf("five timed-out calls to a wedged tmux left the breaker closed:\n%s", logs.String())
	}
}

// sourceStandIn is a signal adapter standing in for one source of a refresh
// round: it answers at once, fails, or hangs until its collection budget
// ends, as a cold caut read does in a CLI process.
type sourceStandIn struct {
	name string
	hang bool
	err  error
}

func (s sourceStandIn) Name() string                   { return s.name }
func (s sourceStandIn) Available(context.Context) bool { return true }
func (s sourceStandIn) Collect(ctx context.Context) (*adapters.SignalBatch, error) {
	switch {
	case s.hang:
		<-ctx.Done()
		return nil, ctx.Err()
	case s.err != nil:
		return nil, s.err
	}
	return &adapters.SignalBatch{Source: s.name, CollectedAt: time.Now()}, nil
}

// A source whose collection timed out was persisted as an unhealthy row and
// published as a "degraded" health event. caut is usually cold in a CLI
// process and warm in serve, so on a host running both, serve's refreshes
// recorded it healthy and every CLI refresh in between degraded, and the
// health attention group alternated "degraded" and "healthy" events. A
// timeout means the source was not refreshed this round: a stored success
// still within its freshness window stands, unrewritten, and the round emits
// nothing for it. Only without one does the timed-out reading stand (a
// CLI-only host with a hung caut still reports it), and a real collection
// error still degrades at once.
func TestTimedOutSourceKeepsItsFreshStoredSuccess(t *testing.T) {
	t.Parallel()
	project := t.TempDir()
	// round runs the refresh's steps after collection, on the real
	// aggregator: the stand-in's collection gets the refresh's per-adapter
	// budget, and a hung one is cut off by it.
	round := func(t *testing.T, store *state.Store, feed *AttentionFeed, source sourceStandIn) *adapters.AggregatedSignals {
		t.Helper()
		aggregator := adapters.NewSignalAggregator(0)
		aggregator.SetAdapterBudget(100 * time.Millisecond)
		aggregator.RegisterAdapter(source)
		signals, err := aggregator.Collect(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		if err := persistNormalizedProjection(store, signals, nil, normalizedProjectionStaleAfter); err != nil {
			t.Fatal(err)
		}
		if err := publishNormalizedAttentionSignals(t.Context(), feed, store, project, signals); err != nil {
			t.Fatal(err)
		}
		return signals
	}
	healthEvents := func(t *testing.T, store *state.Store) []string {
		t.Helper()
		events, err := store.GetAttentionEventsSince(0, 1000)
		if err != nil {
			t.Fatal(err)
		}
		var summaries []string
		for _, event := range events {
			if event.Category == string(EventCategoryHealth) && strings.Contains(event.Summary, "source caut") {
				summaries = append(summaries, event.Summary)
			}
		}
		return summaries
	}
	newStore := func(t *testing.T) (*state.Store, *AttentionFeed) {
		t.Helper()
		store := newProjectionTestStore(t)
		feed := NewAttentionFeed(DefaultAttentionFeedConfig(), WithAttentionStore(store))
		t.Cleanup(func() { ReleaseAttentionFeed(feed) })
		return store, feed
	}
	serve, cli := sourceStandIn{name: "caut"}, sourceStandIn{name: "caut", hang: true}

	t.Run("serve and CLI interleaved", func(t *testing.T) {
		store, feed := newStore(t)
		round(t, store, feed, serve)
		stored, err := store.GetSourceHealth("caut")
		if err != nil || stored == nil || !stored.Healthy {
			t.Fatalf("caut row after serve's successful read = %+v, %v", stored, err)
		}
		for i, source := range []sourceStandIn{cli, serve, cli, cli, serve} {
			signals := round(t, store, feed, source)
			if info := signals.Health.Sources["caut"]; info.Degraded {
				t.Errorf("round %d reported caut degraded (%q) while its stored success was fresh", i, info.DegradedReason)
			}
			row, err := store.GetSourceHealth("caut")
			if err != nil || row == nil {
				t.Fatalf("round %d: caut row %+v, %v", i, row, err)
			}
			if !row.Healthy || row.Status(normalizedProjectionStaleAfter) != state.SourceStatusFresh {
				t.Errorf("round %d left caut row %+v; want the one healthy row", i, row)
			}
			if source.hang && row.LastCheckAt.After(stored.LastCheckAt) {
				t.Errorf("round %d's timed-out read rewrote the stored success (last check %v -> %v)", i, stored.LastCheckAt, row.LastCheckAt)
			}
			stored = row
		}
		if got := healthEvents(t, store); len(got) != 1 || !strings.Contains(got[0], "healthy") {
			t.Fatalf("caut health events across serve and CLI refreshes = %q, want the one first healthy event", got)
		}
	})

	t.Run("CLI-only host with a hung source", func(t *testing.T) {
		store, feed := newStore(t)
		round(t, store, feed, cli)
		row, err := store.GetSourceHealth("caut")
		if err != nil || row == nil || row.Healthy || !strings.Contains(row.LastError, "deadline") {
			t.Fatalf("caut row after a timeout with no stored success = %+v, %v; want the timed-out reading", row, err)
		}
		if got := healthEvents(t, store); len(got) != 1 || !strings.Contains(got[0], "degraded") {
			t.Fatalf("caut health events = %q, want one degraded", got)
		}
	})

	t.Run("stored success past its freshness window", func(t *testing.T) {
		store, feed := newStore(t)
		old := time.Now().UTC().Add(-2 * normalizedProjectionStaleAfter)
		if err := store.UpsertSourceHealth(&state.SourceHealth{SourceName: "caut", Available: true, Healthy: true, LastSuccessAt: &old, LastCheckAt: old}); err != nil {
			t.Fatal(err)
		}
		round(t, store, feed, cli)
		if row, err := store.GetSourceHealth("caut"); err != nil || row == nil || row.Healthy {
			t.Fatalf("a timeout after a stale success left caut row %+v, %v; want the timed-out reading", row, err)
		}
	})

	t.Run("collection error degrades at once", func(t *testing.T) {
		store, feed := newStore(t)
		round(t, store, feed, serve)
		round(t, store, feed, sourceStandIn{name: "caut", err: errors.New("caut: usage read failed")})
		row, err := store.GetSourceHealth("caut")
		if err != nil || row == nil || row.Healthy || !strings.Contains(row.LastError, "usage read failed") {
			t.Fatalf("caut row after a real collection error = %+v, %v; want it degraded", row, err)
		}
		if got := healthEvents(t, store); len(got) != 2 || !strings.Contains(got[1], "degraded") {
			t.Fatalf("caut health events = %q, want healthy then degraded", got)
		}
	})
}
