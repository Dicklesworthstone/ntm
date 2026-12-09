package robot

import (
	"context"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/Dicklesworthstone/ntm/internal/config"
	"github.com/Dicklesworthstone/ntm/internal/resilience"
	"github.com/Dicklesworthstone/ntm/internal/tmux"
)

// --robot-health-oauth read its recorded cooldown from an in-process backoff
// manager that no code path ever wrote, so a cooldown outlasting the visible
// banner was never reported (bd-o6mi7). The session monitor records every rate
// limit it detects into the project's persisted tracker. Run that monitor
// against a pane showing a provider refusal, clear the screen, and check the
// cooldown it recorded is what health reports for the pane.
func TestHealthOAuthReportsCooldownRecordedBySessionMonitor(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("deterministic tmux transport requires a POSIX shell")
	}
	// Only tmux is replaced: it answers both the monitor's activity listing
	// and health's inventory listing for one Codex pane.
	script := "#!/bin/sh\nset -eu\ncase \"$1\" in\n" +
		"  -V) printf 'tmux 3.6a\\n' ;;\n" +
		"  has-session) ;;\n" +
		"  list-panes)\n" +
		"    case \"$*\" in\n" +
		"      *window_activity*) printf '%s\\n' \"$NTM_BACKOFF_TEST_ACTIVITY_PANES\" ;;\n" +
		"      *) printf '%s\\n' \"$NTM_BACKOFF_TEST_PANES\" ;;\n" +
		"    esac ;;\n" +
		"  display-message) printf '%s\\n' \"$NTM_BACKOFF_TEST_ACTIVITY\" ;;\n" +
		"  capture-pane) printf '%s' \"$NTM_BACKOFF_TEST_FRAME\" ;;\n" +
		"  *) exit 2 ;;\nesac\n"
	client := tmux.NewClient("")
	client.Binary = filepath.Join(t.TempDir(), "tmux")
	if err := os.WriteFile(client.Binary, []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	previousClient := tmux.DefaultClient
	tmux.DefaultClient = client
	t.Cleanup(func() { tmux.DefaultClient = previousClient })
	t.Setenv("XDG_DATA_HOME", t.TempDir()) // resilience manifests

	session := "backoff-recorded-" + strconv.FormatInt(time.Now().UnixNano(), 36)
	const paneID = "%7"
	pid, now := strconv.Itoa(os.Getpid()), strconv.FormatInt(time.Now().Unix(), 10)
	title := session + "__cod_1"
	t.Setenv("NTM_BACKOFF_TEST_PANES", strings.Join([]string{
		paneID, "1", title, "cod", "80", "24", "1", pid, "0", "cod", "", "", "0", "[]",
	}, tmux.FieldSeparator))
	t.Setenv("NTM_BACKOFF_TEST_ACTIVITY_PANES", strings.Join([]string{
		paneID, "1", title, "cod", "80", "24", "1", now, pid, "0", "cod", "", "", "0", "[]",
	}, tmux.FieldSeparator))
	t.Setenv("NTM_BACKOFF_TEST_ACTIVITY", now)
	t.Setenv("NTM_BACKOFF_TEST_FRAME", "Error: insufficient_quota\nRate limit exceeded (429), too many requests; retry in 120s\n›\n")

	projectDir := t.TempDir()
	if err := resilience.SaveManifest(&resilience.SpawnManifest{
		Session: session, ProjectDir: projectDir,
		Agents: []resilience.AgentConfig{{PaneID: paneID, PaneIndex: 1, Type: "cod", Command: "codex"}},
	}); err != nil {
		t.Fatalf("save monitor manifest: %v", err)
	}

	cfg := config.Default()
	cfg.Resilience.HealthCheckSeconds = 1
	cfg.Resilience.RateLimit.Detect = true
	cfg.Resilience.RateLimit.Notify = false
	cfg.Notifications.Enabled = false
	cfg.Rotation.Enabled = false
	monitor := resilience.NewMonitor(session, projectDir, cfg, false)
	monitor.RegisterAgentWithBinding(paneID, 1, os.Getpid(), "cod", "", "codex", nil)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	monitor.Start(ctx)
	recordedPath := filepath.Join(projectDir, ".ntm", "rate_limits.json")
	deadline := time.Now().Add(15 * time.Second)
	for {
		if _, err := os.Stat(recordedPath); err == nil {
			break
		}
		if time.Now().After(deadline) {
			monitor.Stop()
			t.Fatalf("session monitor never recorded the rate limit at %s", recordedPath)
		}
		time.Sleep(50 * time.Millisecond)
	}
	monitor.Stop()

	// The banner is gone; only the recorded cooldown can still report it. It
	// is provider-wide, so it is reported in its own field and does not mark
	// the recovered pane limited.
	t.Setenv("NTM_BACKOFF_TEST_FRAME", "• Working (esc to interrupt)\n›\n")
	out, err := GetHealthOAuth(session)
	if err != nil || out == nil || !out.Success || len(out.Agents) != 1 {
		t.Fatalf("GetHealthOAuth() = %+v, %v", out, err)
	}
	health := out.Agents[0]
	if health.RecordedCooldownRemaining <= 60 || health.RecordedCooldownRemaining > 120 || health.RateLimitCount != 1 {
		t.Fatalf("pane health = %+v, want the monitor's recorded 120s cooldown and one recorded limit", health)
	}
	if health.RateLimitStatus != RateLimitOK || health.CooldownRemaining != 0 {
		t.Fatalf("pane health = %+v, want a working pane not limited by the recorded provider cooldown", health)
	}
	if pool := out.Pools["openai"]; pool.RecordedCooldownRemaining != health.RecordedCooldownRemaining || pool.RateLimitedCount != 0 || pool.Recommendation != "continue" {
		t.Fatalf("openai pool = %+v, want the recorded cooldown reported beside a pool of working panes", pool)
	}
}
