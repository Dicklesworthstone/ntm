package context

import (
	stdcontext "context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/Dicklesworthstone/ntm/internal/agent"
	"github.com/Dicklesworthstone/ntm/internal/alerts"
	"github.com/Dicklesworthstone/ntm/internal/assignment"
	"github.com/Dicklesworthstone/ntm/internal/config"
	"github.com/Dicklesworthstone/ntm/internal/rotation"
	"github.com/Dicklesworthstone/ntm/internal/tmux"
)

const rotationReadyClaudeScreen = "Welcome to Claude Code\n────────────────────────\n❯ \n────────────────────────\n  ⏵⏵ bypass permissions on (shift+tab to cycle)\n"

func TestResolveLegacyRotationAbortPreservesClaimsAndReusedPane(t *testing.T) {
	project, commands := setupRotationTmux(t)
	t.Setenv("NTM_DIR", filepath.Join(project, ".ntm"))
	t.Setenv("ROTATION_ORIGINAL_PRESENT", "1")
	pending := makeLegacyFailedRotation(project)
	// The recorded replacement ID now belongs to a different live worker.
	// Recovery cannot infer anything about that process from the old result.
	for suffix, contents := range map[string]string{
		".type": "cod", ".title": "legacy__cod_99", ".launched": "1",
	} {
		if err := os.WriteFile(commands+suffix, []byte(contents), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	now := time.Now().UTC()
	expires := now.Add(time.Hour)
	ledger := assignment.NewStore(pending.SessionName)
	for _, owner := range []*assignment.Assignment{
		{
			BeadID: "bd-original", Pane: 1, AgentType: "claude", AgentName: "OriginalWorker",
			Status: assignment.StatusWorking, AssignedAt: now, IdempotencyKey: "original-generation",
			ClaimActor: "original-claim", ClaimState: assignment.ClaimClaimed, ClaimedAt: &now,
			DispatchState: assignment.DispatchSent, DispatchReceiptID: "original-delivery", DispatchTarget: "%1", OccupancyKey: "%1",
			ReservationRequired: true, ReservationState: assignment.ReservationReserved, ReservationCompleted: true,
			ReservationAgent: "OriginalWorker", ReservationTarget: "%1", ReservationIDs: []int{41},
			ReservedPaths: []string{"internal/original.go"}, ReservationExpiresAt: &expires,
		},
		{
			BeadID: "bd-unrelated", Pane: 0, AgentType: "codex", AgentName: "UnrelatedWorker",
			Status: assignment.StatusWorking, AssignedAt: now, IdempotencyKey: "unrelated-generation",
			ClaimActor: "unrelated-claim", ClaimState: assignment.ClaimClaimed, ClaimedAt: &now,
			DispatchState: assignment.DispatchSent, DispatchReceiptID: "unrelated-delivery", DispatchTarget: "%99", OccupancyKey: "%99",
			ReservationRequired: true, ReservationState: assignment.ReservationReserved, ReservationCompleted: true,
			ReservationAgent: "UnrelatedWorker", ReservationTarget: "%99", ReservationIDs: []int{42},
			ReservedPaths: []string{"internal/unrelated.go"}, ReservationExpiresAt: &expires,
		},
	} {
		ledger.Assignments[owner.BeadID] = owner
	}
	if err := ledger.Save(); err != nil {
		t.Fatal(err)
	}
	ledgerPath := filepath.Join(assignment.StorageDir(), pending.SessionName, "assignments.json")
	before, err := os.ReadFile(ledgerPath)
	if err != nil {
		t.Fatal(err)
	}
	if err := DefaultPendingRotationStore.Add(pending); err != nil {
		t.Fatal(err)
	}
	result := ResolvePendingRotationContext(t.Context(), pending.AgentID, pending.ExecutionID, RotationResolutionAbort, "inspected legacy failure; preserve existing workers", config.Default())
	if !result.Success || !result.RecordOnly || result.State != RotationStateAborted || result.NewPaneID != "" {
		t.Fatalf("legacy abort did not settle without a replacement owner: %+v", result)
	}
	after, err := os.ReadFile(ledgerPath)
	if err != nil {
		t.Fatal(err)
	}
	if string(after) != string(before) {
		t.Fatalf("legacy abort rewrote original or unrelated claims/reservations:\n before %s\n after %s", before, after)
	}
	if calls, err := os.ReadFile(commands); err != nil && !os.IsNotExist(err) || len(calls) != 0 {
		t.Fatalf("legacy abort inspected or changed live panes: %q, %v", calls, err)
	}
}

func TestResolveRotationAbortResumesCrashBoundaries(t *testing.T) {
	for _, boundary := range []string{
		"replacement-already-absent", "barrier-already-aborted", "same-generation-terminal",
		"source-already-released-new-owner", "source-intent-never-fenced", "source-intent-terminal",
		"source-fenced-before-barrier", "source-only-abort-retry", "terminal-journal-only",
	} {
		t.Run(boundary, func(t *testing.T) {
			project, commands := setupRotationTmux(t)
			t.Setenv("ROTATION_ORIGINAL_PRESENT", "1")
			pending := makeRecoveryPending(project)
			receipt := pending.Continuation
			receipt.Phase = rotationAbortStarted
			receipt.Resolution = &RotationResolution{Action: RotationResolutionAbort, Reason: "abandon uncertain replacement", RecordedAt: time.Now().UTC()}
			ledger := assignment.NewStore(pending.SessionName)
			original := &assignment.Assignment{
				BeadID: "bd-recovery", Pane: 1, AgentType: "claude", Status: assignment.StatusWorking, AssignedAt: time.Now().UTC(),
				IdempotencyKey: "original-generation", ClaimActor: "original-claim", ClaimState: assignment.ClaimClaimed,
				DispatchState: assignment.DispatchSent, DispatchReceiptID: "original-delivery", DispatchTarget: "%1", OccupancyKey: "%1",
			}
			ledger.Assignments[original.BeadID] = original
			if err := ledger.Save(); err != nil {
				t.Fatal(err)
			}
			receipt.BeadID, receipt.AssignmentKey = original.BeadID, original.IdempotencyKey
			sourceOnly := strings.HasPrefix(boundary, "source-intent") || boundary == "source-fenced-before-barrier" || boundary == "source-only-abort-retry"
			if sourceOnly {
				receipt.Replacement = tmux.Pane{}
				if boundary != "source-only-abort-retry" {
					receipt.Phase, receipt.Resolution = rotationSourceFenced, nil
				}
			} else {
				current, applied, err := ledger.BeginPaneContinuation(t.Context(), original, receipt.Token)
				if err != nil || !applied {
					t.Fatalf("seed continuation: applied=%v, %v", applied, err)
				}
				current, applied, err = ledger.BindPaneContinuation(t.Context(), current, receipt.Token, assignment.ReassignmentTarget{
					Pane: receipt.Replacement.Index, AgentType: "claude", DispatchTarget: receipt.Replacement.ID, OccupancyKey: receipt.Replacement.ID,
				})
				if err != nil || !applied {
					t.Fatalf("seed replacement binding: applied=%v, %v", applied, err)
				}
				if boundary != "replacement-already-absent" {
					if _, applied, err := ledger.AbortPaneContinuation(t.Context(), current, receipt.Token); err != nil || !applied {
						t.Fatalf("seed already-aborted barrier: applied=%v, %v", applied, err)
					}
				}
			}
			if boundary == "same-generation-terminal" || boundary == "source-intent-terminal" || boundary == "source-already-released-new-owner" {
				if err := ledger.UpdateStatus(original.BeadID, assignment.StatusCompleted); err != nil {
					t.Fatal(err)
				}
			}
			if boundary == "source-already-released-new-owner" {
				receipt.Phase = rotationAbortCommitted
				newOwner := *original
				newOwner.BeadID, newOwner.IdempotencyKey, newOwner.DispatchReceiptID = "bd-new-task", "new-generation", "new-delivery"
				newOwner.Status = assignment.StatusWorking
				ledger.Assignments[newOwner.BeadID] = &newOwner
				if err := ledger.Save(); err != nil {
					t.Fatal(err)
				}
			}
			if boundary == "terminal-journal-only" {
				receipt.Phase = rotationAborted
				t.Setenv("ROTATION_ORIGINAL_PRESENT", "0")
			}
			unfenced := boundary == "source-already-released-new-owner" || strings.HasPrefix(boundary, "source-intent") || boundary == "source-only-abort-retry" || boundary == "terminal-journal-only"
			if !unfenced {
				if err := os.WriteFile(commands+".token.1", []byte(receipt.Token), 0600); err != nil {
					t.Fatal(err)
				}
			}
			if err := DefaultPendingRotationStore.Add(pending); err != nil {
				t.Fatal(err)
			}
			before := ledger.List()
			for _, row := range before {
				row.PaneContinuation = nil
			}
			result := ResolvePendingRotationContext(t.Context(), pending.AgentID, pending.ExecutionID, RotationResolutionAbort, "abandon uncertain replacement", config.Default())
			if !result.Success || result.State != RotationStateAborted || result.NewPaneID != "" || result.ResolutionAction != RotationResolutionAbort {
				t.Fatalf("crash recovery did not settle abandonment: %+v", result)
			}
			if err := ledger.LoadStrict(); err != nil {
				t.Fatal(err)
			}
			for _, want := range before {
				if got := ledger.Get(want.BeadID); !reflect.DeepEqual(got, want) {
					t.Fatalf("recovery changed original or subsequent work:\n got %+v\nwant %+v", got, want)
				}
			}
			log, _ := os.ReadFile(commands)
			for _, forbidden := range []string{"kill-pane", "split-window", "send-keys", "load-buffer", "paste-buffer"} {
				if strings.Contains(string(log), forbidden) {
					t.Fatalf("recovery repeated a completed process or delivery effect %q:\n%s", forbidden, log)
				}
			}
			if unfenced && strings.Contains(string(log), "if-shell") {
				t.Fatalf("journal settlement changed an already released source:\n%s", log)
			}
			if token, err := os.ReadFile(commands + ".token.1"); err != nil && !os.IsNotExist(err) || len(token) != 0 {
				t.Fatalf("original source remained fenced: %q, %v", token, err)
			}
			replayed := ResolvePendingRotationContext(t.Context(), pending.AgentID, pending.ExecutionID, RotationResolutionAbort, "abandon uncertain replacement", config.Default())
			// JSON receipts preserve wall time, not the process-local
			// monotonic clock reading carried by the original response.
			result.Timestamp, replayed.Timestamp = result.Timestamp.UTC(), replayed.Timestamp.UTC()
			if !reflect.DeepEqual(replayed, result) {
				t.Fatalf("recovery did not replay its saved outcome:\n got %+v\nwant %+v", replayed, result)
			}
			after, _ := os.ReadFile(commands)
			if string(after) != string(log) {
				t.Fatal("completed replay inspected or changed later work")
			}
		})
	}
}

func TestResolveRotationAbortRejectsForeignOwnersAndUnrecordedReplacement(t *testing.T) {
	for _, conflict := range []string{"foreign-active-source", "foreign-terminal-sending-source", "foreign-active-replacement", "unrecorded-same-token-replacement", "changed-source-process", "replacement-moved-to-another-session"} {
		t.Run(conflict, func(t *testing.T) {
			project, commands := setupRotationTmux(t)
			t.Setenv("ROTATION_ORIGINAL_PRESENT", "1")
			pending := makeRecoveryPending(project)
			pending.Continuation.Phase = rotationSourceFenced
			if err := os.WriteFile(commands+".token.1", []byte(pending.ExecutionID), 0600); err != nil {
				t.Fatal(err)
			}
			switch conflict {
			case "replacement-moved-to-another-session":
				t.Setenv("ROTATION_GLOBAL_CONFLICT", "1")
				pending.Continuation.Phase = rotationHandoffStarted
				pending.Continuation.Replacement.ID, pending.Continuation.Replacement.PID = "%2", 456
			case "unrecorded-same-token-replacement":
				pending.Continuation.Replacement = tmux.Pane{}
				for suffix, contents := range map[string]string{".type": "cc", ".title": "test__cc_2", ".token.99": pending.ExecutionID} {
					if err := os.WriteFile(commands+suffix, []byte(contents), 0600); err != nil {
						t.Fatal(err)
					}
				}
			case "changed-source-process":
				pending.PanePID, pending.Continuation.Source.PID = 456, 456
			default:
				pane := "%1"
				if conflict == "foreign-active-replacement" {
					pane = "%99"
				}
				status, dispatch := assignment.StatusWorking, assignment.DispatchSent
				if conflict == "foreign-terminal-sending-source" {
					status, dispatch = assignment.StatusCompleted, assignment.DispatchSending
				}
				ledger := assignment.NewStore(pending.SessionName)
				ledger.Assignments["bd-foreign"] = &assignment.Assignment{
					BeadID: "bd-foreign", Pane: 1, AgentType: "claude", Status: status, AssignedAt: time.Now().UTC(),
					IdempotencyKey: "foreign-generation", ClaimActor: "foreign-claim", ClaimState: assignment.ClaimClaimed,
					DispatchState: dispatch, DispatchReceiptID: "foreign-delivery", DispatchTarget: pane, OccupancyKey: pane,
				}
				if err := ledger.Save(); err != nil {
					t.Fatal(err)
				}
			}
			if err := DefaultPendingRotationStore.Add(pending); err != nil {
				t.Fatal(err)
			}
			result := ResolvePendingRotationContext(t.Context(), pending.AgentID, pending.ExecutionID, RotationResolutionAbort, "operator stop", config.Default())
			if result.Success {
				t.Fatalf("recovery accepted changed or incomplete ownership: %+v", result)
			}
			log, _ := os.ReadFile(commands)
			for _, forbidden := range []string{"kill-pane", "if-shell", "split-window", "send-keys", "load-buffer", "paste-buffer"} {
				if strings.Contains(string(log), forbidden) {
					t.Fatalf("rejected recovery changed process ownership via %q:\n%s", forbidden, log)
				}
			}
			if token, err := os.ReadFile(commands + ".token.1"); err != nil || string(token) != pending.ExecutionID {
				t.Fatalf("rejected recovery released original source: %q, %v", token, err)
			}
		})
	}
}

func TestNativeCompactionRequiresFreshAccountingAndCompletedInputState(t *testing.T) {
	for _, mode := range []string{"reduced", "busy_then_reduced", "stale", "same_usage", "different_transcript", "identity_changed", "canceled", "missing_baseline", "session_changed_before_input"} {
		t.Run(mode, func(t *testing.T) {
			expected := tmux.Pane{ID: "%1", PID: 123, Type: tmux.AgentClaude, Command: "node", Width: 120}
			ctx, cancel := stdcontext.WithCancel(stdcontext.Background())
			defer cancel()
			sent, afterCaptures := 0, 0
			before := &TranscriptUsage{Path: "/project/session.jsonl", ProviderSessionID: "session", Model: "claude-opus-4", Tokens: 150000, ContextWindow: 200000, UpdatedAt: time.Now().Add(-time.Second)}
			list := func(stdcontext.Context, string) ([]tmux.Pane, error) {
				pane := expected
				if sent > 0 && mode == "identity_changed" {
					pane.PID++
				}
				return []tmux.Pane{pane}, nil
			}
			capture := func(stdcontext.Context, string) (string, error) {
				if sent > 0 {
					afterCaptures++
					if mode == "busy_then_reduced" && afterCaptures <= 2 {
						return "✻ Sautéing… (ctrl+c to interrupt · 12s · thinking)\n" + rotationReadyClaudeScreen, nil
					}
				}
				return rotationReadyClaudeScreen, nil
			}
			usage := func(_ stdcontext.Context, _ string, prior *TranscriptUsage) (*TranscriptUsage, error) {
				if prior == nil {
					if mode == "missing_baseline" {
						return nil, errors.New("no trustworthy usage")
					}
					copy := *before
					return &copy, nil
				}
				if prior.Path != before.Path {
					t.Fatalf("lost original transcript identity: %+v", prior)
				}
				after := *before
				if sent == 0 {
					if mode == "session_changed_before_input" {
						after.ProviderSessionID = "another-session"
					}
					return &after, nil
				}
				after.Tokens, after.UpdatedAt = 30000, time.Now()
				switch mode {
				case "stale":
					after.UpdatedAt = before.UpdatedAt
				case "same_usage":
					after.Tokens = before.Tokens
				case "different_transcript":
					after.Path = "/project/other-agent.jsonl"
				}
				return &after, nil
			}
			send := func(_ stdcontext.Context, pane, text string, enter bool) error {
				if pane != expected.ID || text != "/compact" || !enter {
					t.Fatalf("unsafe native command: %q %q enter=%v", pane, text, enter)
				}
				sent++
				if mode == "canceled" {
					cancel()
				}
				return nil
			}
			monitor := NewContextMonitor(DefaultMonitorConfig())
			monitor.RegisterAgent("test__cc_1", expected.ID, before.Model)
			monitor.UpdateFromRobotMode("test__cc_1", `{"context_used":199000,"context_limit":200000}`)
			compactor := NewCompactor(monitor, DefaultCompactorConfig())
			// The budget must cover several 1ms polls (busy_then_reduced needs
			// four captures) even under -race on a loaded host; 25ms flaked.
			result := runNativeCompaction(ctx, "test", expected, CompactionCommand{Command: "/compact"}, compactor,
				250*time.Millisecond, time.Millisecond, list, capture, send, usage)
			wantSuccess := mode == "reduced" || mode == "busy_then_reduced"
			if result.Success != wantSuccess {
				t.Fatalf("native compaction = %+v, want success=%v", result, wantSuccess)
			}
			if wantSuccess && (result.TokensBefore != 150000 || result.TokensAfter != 30000 || result.UsageAfter != 15 || result.Method != CompactionBuiltin) {
				t.Fatalf("used cached monitor data instead of live accounting: %+v", result)
			}
			if mode == "busy_then_reduced" && afterCaptures < 4 {
				t.Fatalf("accepted compaction before stable idle observations: %d", afterCaptures)
			}
			wantSends := 1
			if mode == "missing_baseline" || mode == "session_changed_before_input" {
				wantSends = 0
			}
			if sent != wantSends {
				t.Fatalf("sent %d native commands, want %d; %+v", sent, wantSends, result)
			}
		})
	}
}

func TestRotationSummaryWaitsForFreshCompletedResponse(t *testing.T) {
	generator := NewSummaryGenerator(SummaryGeneratorConfig{PromptTimeout: time.Second})
	prompt, startMarker, endMarker := rotationSummaryRequest(generator)
	body := "## CURRENT TASK\nImplement durable scheduling.\n\n## PROGRESS\nQueue admission is complete; recovery remains.\n\n## ACTIVE FILES\n- internal/serve/jobs.go"
	expected := tmux.Pane{ID: "%1", PID: 123, Type: tmux.AgentClaude, Command: "node", Width: 120}
	list := func(stdcontext.Context, string) ([]tmux.Pane, error) { return []tmux.Pane{expected}, nil }
	captures, visibleCaptures := 0, 0
	capture := func(stdcontext.Context, string, int) (string, error) {
		captures++
		switch captures {
		case 1:
			return prompt, nil // The request echo has the same section headers.
		case 2:
			return prompt + "\n" + startMarker + "\n" + body, nil // Still streaming.
		default:
			return prompt + "\n" + startMarker + "\n" + body + "\n" + endMarker, nil
		}
	}
	visible := func(stdcontext.Context, string) (string, error) {
		visibleCaptures++
		if visibleCaptures == 1 {
			return "✻ Sautéing… (ctrl+c to interrupt · 12s · thinking)\n" + rotationReadyClaudeScreen, nil
		}
		return rotationReadyClaudeScreen, nil
	}
	summary, err := waitForRotationSummary(stdcontext.Background(), "test", "test__cc_1", expected, generator, startMarker, endMarker, time.Millisecond, list, capture, visible, nil)
	if err != nil || summary == nil || summary.CurrentTask != "Implement durable scheduling." || summary.Progress != "Queue admission is complete; recovery remains." {
		t.Fatalf("completed summary = %+v, %v", summary, err)
	}
	if captures < 3 || visibleCaptures < 3 || strings.Contains(summary.RawSummary, "What task") {
		t.Fatalf("accepted request/partial/busy response: captures=%d visible=%d summary=%+v", captures, visibleCaptures, summary)
	}
}

func TestRotationSummaryUsesBoundTranscriptAndStillRequiresReadiness(t *testing.T) {
	t.Parallel()
	for _, scenario := range []string{"ready", "binding_changed", "pane_changed", "superseded_while_busy", "busy"} {
		t.Run(scenario, func(t *testing.T) {
			generator := NewSummaryGenerator(SummaryGeneratorConfig{PromptTimeout: 100 * time.Millisecond})
			_, start, end := rotationSummaryRequest(generator)
			r, binding := rotationTranscriptFixture(t, "claude", "{}\n")
			appendRotationTranscript(t, r, rotationTranscriptRecord(t, "claude", "assistant",
				start+"\n## CURRENT TASK\nContinue durable scheduling.\n## PROGRESS\nRecovery is implemented.\n"+end))
			expected := r.pane
			expected.Command = "claude"
			captures := 0
			list := func(stdcontext.Context, string) ([]tmux.Pane, error) {
				pane := expected
				if scenario == "pane_changed" && captures > 0 {
					pane.PID++
				}
				return []tmux.Pane{pane}, nil
			}
			capture := func(stdcontext.Context, string, int) (string, error) {
				return "The terminal has redrawn; the summary is outside scrollback.", nil
			}
			visible := func(stdcontext.Context, string) (string, error) {
				captures++
				if captures == 1 && scenario == "superseded_while_busy" {
					appendRotationTranscript(t, r, rotationTranscriptRecord(t, "claude", "assistant", "The later response has no complete handoff."))
				}
				if scenario == "binding_changed" {
					binding.SessionID = "another-session"
				}
				if captures == 1 || scenario == "busy" {
					return "✻ Sautéing… (ctrl+c to interrupt · 12s · thinking)\n" + rotationReadyClaudeScreen, nil
				}
				return rotationReadyClaudeScreen, nil
			}
			summary, err := waitForRotationSummary(t.Context(), "test", "test__cc_1", expected, generator, start, end, time.Millisecond, list, capture, visible, r)
			if scenario == "ready" {
				if err != nil || summary == nil || summary.CurrentTask != "Continue durable scheduling." || summary.Progress != "Recovery is implemented." || captures < 3 {
					t.Fatalf("transcript handoff did not wait for stable readiness: %+v, %v, captures=%d", summary, err, captures)
				}
			} else if err == nil || summary != nil {
				t.Fatalf("accepted %s transcript despite failed source readiness: %+v, %v", scenario, summary, err)
			}
		})
	}
}

func TestRotationSummaryRejectsEchoPartialAndUnrelatedResponses(t *testing.T) {
	for _, kind := range []string{"echo", "wrapped_echo", "partial", "unrelated"} {
		t.Run(kind, func(t *testing.T) {
			generator := NewSummaryGenerator(SummaryGeneratorConfig{PromptTimeout: 20 * time.Millisecond})
			prompt, startMarker, endMarker := rotationSummaryRequest(generator)
			captured := prompt
			switch kind {
			case "wrapped_echo":
				captured = startMarker + "\n" + SummaryPromptTemplate + "\n" + endMarker
			case "partial":
				captured = startMarker + "\n## CURRENT TASK\nBuild scheduling.\n## PROGRESS\nAdmission complete."
			case "unrelated":
				captured = "NTM_START_old\n## CURRENT TASK\nBuild scheduling.\n## PROGRESS\nAdmission complete.\nNTM_END_old"
			}
			expected := tmux.Pane{ID: "%1", PID: 123, Type: tmux.AgentClaude, Command: "node"}
			list := func(stdcontext.Context, string) ([]tmux.Pane, error) { return []tmux.Pane{expected}, nil }
			capture := func(stdcontext.Context, string, int) (string, error) { return captured, nil }
			visible := func(stdcontext.Context, string) (string, error) { return rotationReadyClaudeScreen, nil }
			summary, err := waitForRotationSummary(stdcontext.Background(), "test", "test__cc_1", expected, generator, startMarker, endMarker, time.Millisecond, list, capture, visible, nil)
			if summary != nil || !errors.Is(err, stdcontext.DeadlineExceeded) {
				t.Fatalf("invalid summary accepted: %+v, %v", summary, err)
			}
		})
	}
}

func TestReplacementShellWaitsForStableIdleAndRejectsRebinding(t *testing.T) {
	// An unused PID keeps the command fixture independent of the test runner's argv.
	expected := tmux.Pane{ID: "%99", PID: 99999999, Type: tmux.AgentCodex, WindowIndex: 2, Index: 3, RotationToken: "attempt", Command: "bash"}
	commands := []string{"git", "bash", "direnv", "bash", "bash"}
	calls := 0
	list := func(ctx stdcontext.Context, session string) ([]tmux.Pane, error) {
		if session != "project" || calls >= len(commands) {
			t.Fatalf("unexpected observation %q #%d", session, calls)
		}
		p := expected
		p.Command = commands[calls]
		calls++
		return []tmux.Pane{p}, nil
	}
	if err := waitForReplacementShell(t.Context(), "project", expected, time.Millisecond, list); err != nil || calls != len(commands) {
		t.Fatalf("shell became ready after %d observations: %v", calls, err)
	}
	for _, tc := range []struct {
		name   string
		change func(*tmux.Pane)
	}{
		{"respawn", func(p *tmux.Pane) { p.PID++ }},
		{"replaced", func(p *tmux.Pane) { p.ID = "%11" }},
		{"fence", func(p *tmux.Pane) { p.RotationToken = "" }},
		{"provider", func(p *tmux.Pane) { p.Type = tmux.AgentClaude }},
		{"window", func(p *tmux.Pane) { p.WindowIndex++ }},
		{"index", func(p *tmux.Pane) { p.Index++ }},
		{"exited", func(p *tmux.Pane) { p.Dead = true }},
		{"service", func(p *tmux.Pane) { p.Service = "cm" }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			n := 0
			err := waitForReplacementShell(t.Context(), "project", expected, time.Millisecond, func(stdcontext.Context, string) ([]tmux.Pane, error) {
				n++
				p := expected
				if n == 2 {
					tc.change(&p)
				}
				return []tmux.Pane{p}, nil
			})
			if err == nil || n != 2 {
				t.Fatalf("continued through changed binding: observations=%d err=%v", n, err)
			}
		})
	}
	ctx, cancel := stdcontext.WithCancel(t.Context())
	defer cancel()
	err := waitForReplacementShell(ctx, "project", expected, time.Second, func(stdcontext.Context, string) ([]tmux.Pane, error) {
		cancel()
		p := expected
		p.Command = "node"
		return []tmux.Pane{p}, nil
	})
	if !errors.Is(err, stdcontext.Canceled) {
		t.Fatalf("busy shell ignored cancellation: %v", err)
	}
}

func TestRotationFailureHistoryUsesConfirmedUsage(t *testing.T) {
	const agentID = "test__cc_1"
	for _, tc := range []struct {
		name                string
		live, leaseConflict bool
		want                float64
	}{
		{"before handoff", false, false, 71.11},
		{"ownership contested", false, true, 71.11},
		{"fresh estimate", true, false, 80},
	} {
		t.Run(tc.name, func(t *testing.T) {
			original := DefaultRotationHistoryStore
			DefaultRotationHistoryStore = NewRotationHistoryStoreWithPath(filepath.Join(t.TempDir(), "history.jsonl"))
			t.Cleanup(func() { DefaultRotationHistoryStore = original })
			monitor := NewContextMonitor(DefaultMonitorConfig())
			monitor.RegisterAgent(agentID, "%1", "claude-opus-4")
			if tc.live {
				monitor.UpdateFromRobotMode(agentID, `{"context_used":160000,"context_limit":200000}`)
			}
			spawner := NewMockPaneSpawner()
			spawner.panes = []tmux.Pane{{ID: "%1", Title: agentID, Type: tmux.AgentClaude}}
			spawner.sendError = errors.New("summary request failed")
			cfg := config.DefaultContextRotationConfig()
			cfg.TryCompactFirst = false
			r := NewRotator(RotatorConfig{Monitor: monitor, Spawner: spawner, Config: cfg})
			r.lifecycle = rotation.NewLifecycleCoordinator()
			if tc.leaseConflict {
				if _, err := r.lifecycle.Acquire("%1", "other", "", "restart"); err != nil {
					t.Fatal(err)
				}
			}
			r.pending[agentID] = &PendingRotation{SessionName: "test", AgentID: agentID, PaneID: "%1", ContextPercent: 71.11}
			result := r.ConfirmRotationContext(t.Context(), agentID, ConfirmRotate, 0)
			records, err := DefaultRotationHistoryStore.ReadAll()
			if result.State != RotationStateFailed || err != nil || len(records) != 1 || records[0].Success ||
				records[0].ContextBefore != tc.want || records[0].FailureReason != result.Error || len(spawner.killAttempts) != 0 {
				t.Fatalf("history=%+v err=%v result=%+v kills=%v", records, err, result, spawner.killAttempts)
			}
		})
	}
}

func TestRotationReadinessRequiresStableLivePrompt(t *testing.T) {
	for _, initial := range []struct {
		name    string
		command string
		screen  string
	}{
		{"shell_with_stale_prompt", "bash", rotationReadyClaudeScreen},
		{"blank_startup", "node", ""},
		{"banner_without_composer", "node", "Welcome to Claude Code"},
		{"version_banner_without_composer", "node", "Claude Code v1.0.0\nWelcome back"},
		{"interpreter_prompt", "node", "Welcome to Node.js\n> "},
		{"unsubmitted_draft", "node", strings.Replace(rotationReadyClaudeScreen, "❯ ", "❯ unfinished instructions", 1)},
	} {
		t.Run(initial.name, func(t *testing.T) {
			expected := tmux.Pane{ID: "%99", PID: 321, Type: tmux.AgentClaude, Command: "node"}
			observations, captures := 0, 0
			list := func(ctx stdcontext.Context, session string) ([]tmux.Pane, error) {
				if session != "rotation" {
					t.Fatalf("unexpected session %q", session)
				}
				observations++
				pane := expected
				if observations == 1 {
					pane.Command = initial.command
				}
				// A title rewrite and logical-index change cannot move the target.
				pane.Title, pane.Index = "agent changed its title", 8
				return []tmux.Pane{{ID: "%2", PID: 2, Title: "rotation__cc_1"}, pane}, nil
			}
			capture := func(ctx stdcontext.Context, paneID string) (string, error) {
				if paneID != "%99" {
					t.Fatalf("capture target = %q, want physical replacement", paneID)
				}
				captures++
				if observations == 1 {
					return initial.screen, nil
				}
				return rotationReadyClaudeScreen, nil
			}
			pane, err := waitForRotationReady(stdcontext.Background(), "rotation", expected, time.Second, time.Millisecond, list, capture)
			if err != nil || pane.ID != expected.ID || observations < 4 || captures < 2 {
				t.Fatalf("readiness = %+v, %v; observations=%d captures=%d", pane, err, observations, captures)
			}
		})
	}
}

func TestRotationReadinessRejectsBusyComposerChrome(t *testing.T) {
	for _, tc := range []struct {
		name      string
		agentType tmux.AgentType
		output    string
	}{
		{"codex", tmux.AgentCodex, "OpenAI Codex\n• Working (4m 51s • esc to interrupt)\n› \n47% context left · ? for shortcuts"},
		{"claude", tmux.AgentClaude, "Welcome to Claude Code\n✻ Sautéing… (ctrl+c to interrupt · 12s · thinking)\n────────────────────────\n❯ \n────────────────────────\n  ⏵⏵ bypass permissions on"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			pane := tmux.Pane{ID: "%99", PID: 321, Type: tc.agentType, Command: "node", Width: 120}
			if ready, reason := rotationPromptReady(tc.output, pane); ready || !strings.Contains(reason, "processing") {
				t.Fatalf("busy composer readiness = %v, %q", ready, reason)
			}
		})
	}
}

func TestRotationReadinessRejectsChangedOrUnobservableReplacement(t *testing.T) {
	for _, tc := range []struct {
		name       string
		mutate     func(*tmux.Pane)
		listErr    error
		captureErr error
		missing    bool
		want       string
	}{
		{name: "respawned", mutate: func(p *tmux.Pane) { p.PID++ }, want: "identity changed"},
		{name: "wrong_agent", mutate: func(p *tmux.Pane) { p.Type = tmux.AgentCodex }, want: "identity changed"},
		{name: "service", mutate: func(p *tmux.Pane) { p.Service = "cm" }, want: "identity changed"},
		{name: "dead", mutate: func(p *tmux.Pane) { p.Dead = true }, want: "process exited"},
		{name: "missing_same_title", missing: true, want: "not found"},
		{name: "pane_read_failure", listErr: errors.New("topology unavailable"), want: "topology unavailable"},
		{name: "capture_failure", captureErr: errors.New("capture unavailable"), want: "capture unavailable"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			expected := tmux.Pane{ID: "%99", PID: 321, Type: tmux.AgentClaude, Command: "node"}
			list := func(stdcontext.Context, string) ([]tmux.Pane, error) {
				pane := expected
				if tc.mutate != nil {
					tc.mutate(&pane)
				}
				if tc.missing {
					pane.ID, pane.Title = "%100", expected.Title
				}
				return []tmux.Pane{pane}, tc.listErr
			}
			capture := func(stdcontext.Context, string) (string, error) { return rotationReadyClaudeScreen, tc.captureErr }
			_, err := waitForRotationReady(stdcontext.Background(), "rotation", expected, time.Second, time.Millisecond, list, capture)
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("readiness error = %v, want %q", err, tc.want)
			}
		})
	}
}

func TestRotationReadinessRechecksIdentityAfterCapture(t *testing.T) {
	expected := tmux.Pane{ID: "%99", PID: 321, Type: tmux.AgentClaude, Command: "node"}
	observed := expected
	captures := 0
	list := func(stdcontext.Context, string) ([]tmux.Pane, error) { return []tmux.Pane{observed}, nil }
	capture := func(stdcontext.Context, string) (string, error) {
		captures++
		if captures == 2 {
			observed.PID++
		}
		return rotationReadyClaudeScreen, nil
	}
	_, err := waitForRotationReady(stdcontext.Background(), "rotation", expected, time.Second, time.Millisecond, list, capture)
	if err == nil || !strings.Contains(err.Error(), "identity changed") {
		t.Fatalf("readiness after capture-time respawn = %v", err)
	}
}

func TestRotationReadinessBoundsShellAndBlockingCapture(t *testing.T) {
	for _, blockingCapture := range []bool{false, true} {
		t.Run(strconv.FormatBool(blockingCapture), func(t *testing.T) {
			expected := tmux.Pane{ID: "%99", PID: 321, Type: tmux.AgentClaude, Command: "bash"}
			if blockingCapture {
				expected.Command = "node"
			}
			list := func(stdcontext.Context, string) ([]tmux.Pane, error) { return []tmux.Pane{expected}, nil }
			capture := func(ctx stdcontext.Context, _ string) (string, error) {
				<-ctx.Done()
				return "", ctx.Err()
			}
			started := time.Now()
			_, err := waitForRotationReady(stdcontext.Background(), "rotation", expected, 20*time.Millisecond, time.Millisecond, list, capture)
			if !errors.Is(err, stdcontext.DeadlineExceeded) || time.Since(started) > time.Second {
				t.Fatalf("bounded readiness = %v, elapsed=%s", err, time.Since(started))
			}
		})
	}
}

type observedRotationSpawner struct {
	*MockPaneSpawner
	replacement tmux.Pane
	deliveryErr error
	cleanupErr  error
	delivered   bool
}

func (s *observedRotationSpawner) SpawnReplacementContext(ctx stdcontext.Context, _ string, _ tmux.Pane, _ int, _ string, prepare func(stdcontext.Context, tmux.Pane) error) (tmux.Pane, error) {
	s.spawnedPanes = append(s.spawnedPanes, s.replacement.ID)
	if prepare != nil {
		if err := prepare(ctx, s.replacement); err != nil {
			return s.replacement, err
		}
	}
	return s.replacement, nil
}

func (s *observedRotationSpawner) DeliverHandoffContext(ctx stdcontext.Context, _ string, pane tmux.Pane, prompt string, beforeSubmit func(stdcontext.Context) error) error {
	if pane.ID != s.replacement.ID || pane.PID != s.replacement.PID || !strings.Contains(prompt, "handoff") && !strings.Contains(strings.ToLower(prompt), "context") {
		return errors.New("incorrect replacement or missing handoff")
	}
	if beforeSubmit != nil {
		if err := beforeSubmit(ctx); err != nil {
			return &rotationHandoffError{err: err}
		}
	}
	s.delivered = true
	return s.deliveryErr
}

func (s *observedRotationSpawner) KillRotationPaneContext(_ stdcontext.Context, _ string, pane tmux.Pane) error {
	s.killAttempts = append(s.killAttempts, pane.ID)
	if s.cleanupErr != nil {
		return s.cleanupErr
	}
	s.killedPanes = append(s.killedPanes, pane.ID)
	return nil
}

func TestConfirmRotationReadinessFailurePreservesOriginalMonitor(t *testing.T) {
	savedDelay := MaxRotationDelay
	MaxRotationDelay = 5 * time.Millisecond
	t.Cleanup(func() { MaxRotationDelay = savedDelay })
	workDir, _ := setupRotationTmux(t)
	t.Setenv("ROTATION_CAPTURE", "Work in progress: implement the durable scheduler and preserve pending jobs.")
	monitor := NewContextMonitor(DefaultMonitorConfig())
	const agentID = "test__cc_1"
	monitor.RegisterAgent(agentID, "%1", "claude-opus-4")
	monitor.RecordMessage(agentID, 1000, 1000)
	original := *monitor.GetState(agentID)
	spawner := &observedRotationSpawner{
		MockPaneSpawner: NewMockPaneSpawner(),
		replacement:     tmux.Pane{ID: "%99", PID: 321, Type: tmux.AgentClaude, Command: "node"},
		deliveryErr:     &rotationHandoffError{err: fmt.Errorf("replacement never drew a composer: %w", stdcontext.DeadlineExceeded)},
		cleanupErr:      errors.New("replacement process identity changed"),
	}
	spawner.panes = []tmux.Pane{{ID: "%1", PID: 123, Title: agentID, Type: tmux.AgentClaude, Command: "node"}}
	cfg := config.DefaultContextRotationConfig()
	cfg.TryCompactFirst = false
	r := NewRotator(RotatorConfig{Monitor: monitor, Spawner: spawner, Config: cfg})
	r.EnqueuePendingRotation("test", agentID, "%1", 95, nil, workDir)
	result := r.ConfirmRotationContext(stdcontext.Background(), agentID, ConfirmRotate, 0)
	if result.Success || result.State != RotationStateFailed || !spawner.delivered || !strings.Contains(result.Error, "original agent preserved") {
		t.Fatalf("failed readiness result = %+v, delivered=%v", result, spawner.delivered)
	}
	if !strings.Contains(result.Error, "identity changed") || len(spawner.killedPanes) != 0 || len(spawner.killAttempts) != 1 || spawner.killAttempts[0] != "%99" {
		t.Fatalf("cleanup did not preserve uncertain process: %+v, killed=%v attempts=%v", result, spawner.killedPanes, spawner.killAttempts)
	}
	if current := monitor.GetState(agentID); current == nil || *current != original {
		t.Fatalf("original monitor changed: %+v, want %+v", current, original)
	}
	if !r.HasPendingRotation(agentID) {
		t.Fatal("failed handoff consumed the pending confirmation")
	}
}

func TestConfirmRotationCancellationPreservesPendingAndPredecessor(t *testing.T) {
	monitor := NewContextMonitor(DefaultMonitorConfig())
	monitor.RegisterAgent("test__cc_1", "%1", "claude-opus-4")
	spawner := NewMockPaneSpawner()
	r := NewRotator(RotatorConfig{Monitor: monitor, Spawner: spawner})
	r.EnqueuePendingRotation("test", "test__cc_1", "%1", 95, nil, t.TempDir())
	ctx, cancel := stdcontext.WithCancel(stdcontext.Background())
	cancel()
	result := r.ConfirmRotationContext(ctx, "test__cc_1", ConfirmRotate, 0)
	if result.Success || !strings.Contains(result.Error, "canceled") || !r.HasPendingRotation("test__cc_1") || len(spawner.spawnedPanes) != 0 || len(spawner.sentBuffers) != 0 {
		t.Fatalf("canceled confirmation mutated pending work: %+v", result)
	}
}

func TestConfirmRotationContextCancelsCompactionBeforeFurtherCommands(t *testing.T) {
	for _, action := range []ConfirmAction{ConfirmCompact, ConfirmRotate} {
		t.Run(string(action), func(t *testing.T) {
			monitor := NewContextMonitor(DefaultMonitorConfig())
			monitor.RegisterAgent("test__cc_1", "%1", "claude-opus-4")
			monitor.UpdateFromRobotMode("test__cc_1", `{"context_used":180000,"context_limit":200000}`)
			spawner := NewMockPaneSpawner()
			spawner.panes = []tmux.Pane{{ID: "%1", Title: "test__cc_1", Type: tmux.AgentClaude}}
			r := NewRotator(RotatorConfig{Monitor: monitor, Spawner: spawner, Config: config.DefaultContextRotationConfig()})
			r.lifecycle = rotation.NewLifecycleCoordinator()
			r.EnqueuePendingRotation("test", "test__cc_1", "%1", 95, nil, t.TempDir())
			ctx, cancel := stdcontext.WithTimeout(stdcontext.Background(), 20*time.Millisecond)
			defer cancel()
			started := time.Now()
			result := r.ConfirmRotationContext(ctx, "test__cc_1", action, 0)
			if result.Success || !strings.Contains(result.Error, "deadline exceeded") || time.Since(started) > time.Second {
				t.Fatalf("compaction cancellation = %+v, elapsed=%s", result, time.Since(started))
			}
			if len(spawner.sentKeys["%1"])+len(spawner.sentBuffers["%1"]) != 1 || len(spawner.spawnedPanes) != 0 || len(spawner.killedPanes) != 0 {
				t.Fatalf("commands continued after cancellation: keys=%v buffers=%v spawned=%v killed=%v", spawner.sentKeys, spawner.sentBuffers, spawner.spawnedPanes, spawner.killedPanes)
			}
			if !r.HasPendingRotation("test__cc_1") {
				t.Fatal("canceled execution consumed the pending confirmation")
			}
		})
	}
}

// compactingPaneSpawner models an agent whose builtin /compact command shrinks
// its reported context to afterStatus.
type compactingPaneSpawner struct {
	*MockPaneSpawner
	monitor     *ContextMonitor
	agentID     string
	afterStatus string
}

func (s *compactingPaneSpawner) SendKeys(paneID, text string, enter bool) error {
	if err := s.MockPaneSpawner.SendKeys(paneID, text, enter); err != nil {
		return err
	}
	if strings.TrimSpace(text) == "/compact" {
		s.monitor.UpdateFromRobotMode(s.agentID, s.afterStatus)
	}
	return nil
}

// bd-z92f0: the compaction-first path of a confirmed rotation (what the
// coordinator's auto-confirm runs) records its compaction and the source
// persona in rotation history, whether compaction averts the rotation or the
// rotation goes ahead after compaction fell short.
func TestConfirmRotationRecordsCompactionAndProfileInHistory(t *testing.T) {
	savedDelay := MaxRotationDelay
	MaxRotationDelay = 5 * time.Millisecond
	t.Cleanup(func() { MaxRotationDelay = savedDelay })

	const agentID = "test__cc_1"
	for _, tc := range []struct {
		name        string
		afterStatus string
		wantAverted bool
	}{
		{"compaction averts rotation", `{"context_used":40000,"context_limit":200000}`, true},
		{"rotation after insufficient compaction", `{"context_used":175000,"context_limit":200000}`, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			originalHistory := DefaultRotationHistoryStore
			DefaultRotationHistoryStore = NewRotationHistoryStoreWithPath(filepath.Join(t.TempDir(), "rotations.jsonl"))
			t.Cleanup(func() { DefaultRotationHistoryStore = originalHistory })

			monitor := NewContextMonitor(DefaultMonitorConfig())
			monitor.RegisterAgent(agentID, "%1", "claude-opus-4")
			monitor.UpdateFromRobotMode(agentID, `{"context_used":180000,"context_limit":200000}`)
			spawner := &compactingPaneSpawner{MockPaneSpawner: NewMockPaneSpawner(), monitor: monitor, agentID: agentID, afterStatus: tc.afterStatus}
			spawner.panes = []tmux.Pane{{ID: "%1", Title: agentID, Type: tmux.AgentClaude}}
			cfg := config.DefaultContextRotationConfig()
			if !cfg.TryCompactFirst {
				t.Fatal("fixture must exercise the default compaction-first preference")
			}
			// The request is due: usage (90%) is at or above the rotate
			// threshold, so a compaction that ends below it averts it.
			cfg.RotateThreshold = 0.85
			compactor := NewCompactor(monitor, CompactorConfig{MinReduction: 0.10, BuiltinTimeout: time.Millisecond, SummarizeTimeout: time.Millisecond})
			r := NewRotator(RotatorConfig{Monitor: monitor, Compactor: compactor, Spawner: spawner, Config: cfg, SourcePersona: "reviewer"})
			r.lifecycle = rotation.NewLifecycleCoordinator()
			r.EnqueuePendingRotation("test", agentID, "%1", 90, nil, t.TempDir())

			result := r.ConfirmRotationContext(stdcontext.Background(), agentID, ConfirmRotate, 0)
			if got := spawner.sentKeys["%1"]; len(got) == 0 || got[0] != "/compact" {
				t.Fatalf("compaction was not attempted first: keys=%v result=%+v", spawner.sentKeys, result)
			}

			records, err := DefaultRotationHistoryStore.ReadAll()
			if err != nil {
				t.Fatal(err)
			}
			if len(records) != 1 {
				t.Fatalf("history records = %+v, want exactly 1 (result %+v)", records, result)
			}
			rec := records[0]
			if rec.Profile != "reviewer" || !rec.CompactionTried || rec.AgentType != "claude" || rec.Averted != tc.wantAverted {
				t.Fatalf("history record = %+v", rec)
			}
			stats, err := DefaultRotationHistoryStore.GetStats()
			if err != nil {
				t.Fatal(err)
			}
			if stats.CompactionAttempts != 1 || stats.RotationsByProfile["reviewer"] != 1 || stats.RotationsByAgentType["claude"] != 1 {
				t.Fatalf("stats = %+v", stats)
			}

			if tc.wantAverted {
				if !result.Success || result.State != RotationStateAborted || len(spawner.spawnedPanes) != 0 {
					t.Fatalf("compaction did not avert the rotation: %+v spawned=%v", result, spawner.spawnedPanes)
				}
				// No replacement took over, so the averted record is not
				// written as a successful rotation; builds that read only
				// success must not count it as one.
				if rec.CompactionResult != "success" || rec.CompactionMethod != string(CompactionBuiltin) || rec.Success ||
					rec.Method != RotationThresholdExceeded || rec.ContextBefore != 90 || rec.ContextAfter != 20 {
					t.Fatalf("averted record = %+v", rec)
				}
				if stats.AvertedRotations != 1 || stats.TotalRotations != 0 || stats.CompactionSuccesses != 1 {
					t.Fatalf("averted stats = %+v", stats)
				}
				return
			}
			if len(spawner.spawnedPanes) != 1 {
				t.Fatalf("rotation did not proceed after insufficient compaction: %+v spawned=%v", result, spawner.spawnedPanes)
			}
			if rec.CompactionResult != "failed" || rec.Method != RotationCompactionFailed || rec.Success != result.Success {
				t.Fatalf("post-compaction rotation record = %+v (result %+v)", rec, result)
			}
			if stats.AvertedRotations != 0 || stats.TotalRotations != 1 || stats.CompactionSuccesses != 0 {
				t.Fatalf("post-compaction rotation stats = %+v", stats)
			}
		})
	}
}

// A compaction averts a rotation only if it takes usage from at or above the
// rotate threshold to below it. Meeting the compactor's 10-point reduction
// target is not enough: 95% -> 85% under an 80% threshold averts nothing, and
// compacting an agent already under the threshold averts a rotation that was
// never due. Neither may be recorded as averted. Covers both compaction paths
// a pending request can take: confirm --action=compact and the
// compaction-first preference of a confirmed rotate. These requests carry no
// recorded trigger, so they are judged against rotate_threshold.
//
// bd-e6a3z: a compaction that leaves the rotation due no longer reports
// success and clears the request (which the coordinator then raised again on
// its next tick); the request stays pending and the result says so.
func TestCompactionRecordsAvertedOnlyWhenUsageCrossesRotateThreshold(t *testing.T) {
	savedDelay := MaxRotationDelay
	MaxRotationDelay = 5 * time.Millisecond
	t.Cleanup(func() { MaxRotationDelay = savedDelay })

	const agentID = "test__cc_1"
	for _, tc := range []struct {
		name           string
		action         ConfirmAction
		pendingPercent float64
		beforeStatus   string
		afterStatus    string
		wantAverted    bool
		wantDue        bool
		wantError      string
	}{
		{"compact leaves usage above threshold", ConfirmCompact, 95,
			`{"context_used":190000,"context_limit":200000}`, `{"context_used":170000,"context_limit":200000}`, false, true,
			"compaction succeeded but usage 85.0% is still at or above the rotation threshold 80.0%; rotation is still due and the request remains pending"},
		{"compact takes usage below threshold", ConfirmCompact, 95,
			`{"context_used":190000,"context_limit":200000}`, `{"context_used":100000,"context_limit":200000}`, true, false,
			"compaction succeeded, rotation not needed"},
		{"compact on a request that was not due", ConfirmCompact, 75,
			`{"context_used":150000,"context_limit":200000}`, `{"context_used":60000,"context_limit":200000}`, false, false,
			"compaction succeeded, rotation not needed"},
		{"compaction-first rotate on a request that was not due", ConfirmRotate, 75,
			`{"context_used":150000,"context_limit":200000}`, `{"context_used":60000,"context_limit":200000}`, false, false,
			"compaction succeeded, rotation not needed"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			originalHistory, originalPending := DefaultRotationHistoryStore, DefaultPendingRotationStore
			DefaultRotationHistoryStore = NewRotationHistoryStoreWithPath(filepath.Join(t.TempDir(), "rotations.jsonl"))
			DefaultPendingRotationStore = NewPendingRotationStoreWithPath(filepath.Join(t.TempDir(), "pending.jsonl"))
			t.Cleanup(func() { DefaultRotationHistoryStore, DefaultPendingRotationStore = originalHistory, originalPending })

			monitor := NewContextMonitor(DefaultMonitorConfig())
			monitor.RegisterAgent(agentID, "%1", "claude-opus-4")
			monitor.UpdateFromRobotMode(agentID, tc.beforeStatus)
			spawner := &compactingPaneSpawner{MockPaneSpawner: NewMockPaneSpawner(), monitor: monitor, agentID: agentID, afterStatus: tc.afterStatus}
			spawner.panes = []tmux.Pane{{ID: "%1", Title: agentID, Type: tmux.AgentClaude}}
			cfg := config.DefaultContextRotationConfig()
			cfg.RotateThreshold = 0.80
			compactor := NewCompactor(monitor, CompactorConfig{MinReduction: 0.10, BuiltinTimeout: time.Millisecond, SummarizeTimeout: time.Millisecond})
			r := NewRotator(RotatorConfig{Monitor: monitor, Compactor: compactor, Spawner: spawner, Config: cfg})
			r.lifecycle = rotation.NewLifecycleCoordinator()
			r.EnqueuePendingRotation("test", agentID, "%1", tc.pendingPercent, nil, t.TempDir())

			result := r.ConfirmRotationContext(stdcontext.Background(), agentID, tc.action, 0)
			if got := spawner.sentKeys["%1"]; len(got) == 0 || got[0] != "/compact" {
				t.Fatalf("compaction was not attempted: keys=%v result=%+v", spawner.sentKeys, result)
			}
			// Every case's compaction met the 10-point target and no
			// replacement was started.
			if len(spawner.spawnedPanes) != 0 || result.Error != tc.wantError {
				t.Fatalf("result = %+v spawned=%v, want %q and no replacement", result, spawner.spawnedPanes, tc.wantError)
			}
			stored, err := GetPendingRotationByID(agentID)
			if err != nil {
				t.Fatal(err)
			}
			if tc.wantDue {
				if result.Success || result.State != RotationStatePending || !result.RotationDue {
					t.Fatalf("result = %+v, want the rotation reported still due", result)
				}
				if !r.HasPendingRotation(agentID) || stored == nil {
					t.Fatalf("a request compaction did not resolve was cleared: memory=%v stored=%+v", r.HasPendingRotation(agentID), stored)
				}
			} else {
				if !result.Success || result.State != RotationStateAborted || result.RotationDue {
					t.Fatalf("result = %+v, want aborted success", result)
				}
				if r.HasPendingRotation(agentID) || stored != nil {
					t.Fatalf("a resolved request stayed pending: memory=%v stored=%+v", r.HasPendingRotation(agentID), stored)
				}
			}

			records, err := DefaultRotationHistoryStore.ReadAll()
			if err != nil {
				t.Fatal(err)
			}
			stats, err := DefaultRotationHistoryStore.GetStats()
			if err != nil {
				t.Fatal(err)
			}
			failed, err := DefaultRotationHistoryStore.ReadFailed()
			if err != nil {
				t.Fatal(err)
			}
			if len(failed) != 0 || stats.TotalRotations != 0 || stats.SuccessCount != 0 || stats.FailureCount != 0 {
				t.Fatalf("no rotation was attempted, yet history reports one: failed=%+v stats=%+v", failed, stats)
			}
			if !tc.wantAverted {
				if len(records) != 0 || stats.AvertedRotations != 0 {
					t.Fatalf("compaction that averted nothing was recorded: records=%+v stats=%+v", records, stats)
				}
				return
			}
			if len(records) != 1 {
				t.Fatalf("history records = %+v, want exactly the averted request", records)
			}
			rec := records[0]
			if !rec.Averted || rec.Success || rec.Method != RotationThresholdExceeded || !rec.CompactionTried ||
				rec.CompactionResult != "success" || rec.ContextBefore != 95 || rec.ContextAfter != 50 || rec.NewPaneID != "" {
				t.Fatalf("averted record = %+v", rec)
			}
			if stats.AvertedRotations != 1 || stats.CompactionAttempts != 1 || stats.CompactionSuccesses != 1 {
				t.Fatalf("averted stats = %+v", stats)
			}
		})
	}
}

// bd-e6a3z: the coordinator raises a request from usage_percent_threshold,
// restart_if_tokens_above or restart_if_session_hours, but the rotator judged
// every request against context_rotation.rotate_threshold (95% here). A
// request now carries its trigger and threshold through the pending store,
// and is judged against them:
//
//   - usage_percent: resolved once usage is no longer above the threshold.
//   - tokens_above: resolved once tokens are no longer above the threshold.
//   - session_age: never resolved by compaction, which keeps the same
//     conversation; compaction-first is skipped and the agent is rotated.
//
// Unresolved, a confirm --action=compact leaves the request pending, and a
// confirmed rotate goes ahead with the rotation. Averted is recorded only for
// a request that was due when compaction began and that compaction resolved.
//
// bd-1j9to: a request records every check that raised it (also), and
// compaction resolves it only if it resolves all of them; one also raised by
// session age is never resolved by compaction. Rows with also set are stored
// as the coordinator now writes them (every trigger, the first repeated as
// the single trigger); the others as the build that recorded one trigger
// wrote them, which must still load and be judged as before.
//
// S3-F3: confirm --action=compact on a request compaction can never resolve
// (session age) is refused before anything is typed: compacting rewrote the
// conversation and then reported the rotation still due.
func TestPendingRotationJudgedAgainstItsTrigger(t *testing.T) {
	savedDelay := MaxRotationDelay
	MaxRotationDelay = 5 * time.Millisecond
	t.Cleanup(func() { MaxRotationDelay = savedDelay })

	const agentID = "test__cc_1"
	usage := func(tokens int) string {
		return fmt.Sprintf(`{"context_used":%d,"context_limit":200000}`, tokens)
	}
	for _, tc := range []struct {
		name          string
		action        ConfirmAction
		trigger       string
		threshold     float64
		also          string // further recorded triggers, as JSON objects
		before, after int    // tokens of a 200k window
		wantCompacted bool
		want          string // "due", "resolved" or "rotated"
		wantAverted   bool
	}{
		{"usage: compacting 95% to 85% under 80% leaves it due", ConfirmCompact, "usage_percent", 80, "", 190000, 170000, true, "due", false},
		{"usage: compacting 85% to 70% under 80% averts it", ConfirmCompact, "usage_percent", 80, "", 170000, 140000, true, "resolved", true},
		{"usage: compaction-first to 85% under 80% still rotates", ConfirmRotate, "usage_percent", 80, "", 190000, 170000, true, "rotated", false},
		{"tokens: compacting to 170k over 150k leaves it due", ConfirmCompact, "tokens_above", 150000, "", 190000, 170000, true, "due", false},
		{"tokens: compacting to 120k under 150k averts it", ConfirmCompact, "tokens_above", 150000, "", 190000, 120000, true, "resolved", true},
		{"tokens: compaction-first to 170k over 150k still rotates", ConfirmRotate, "tokens_above", 150000, "", 190000, 170000, true, "rotated", false},
		{"age: compaction is refused and it stays due", ConfirmCompact, "session_age", 8, "", 190000, 100000, false, "due", false},
		{"age: compaction-first is skipped and it rotates", ConfirmRotate, "session_age", 8, "", 190000, 100000, false, "rotated", false},
		{"usage and tokens: compacting to 77.5% with 155k over 150k leaves it due", ConfirmCompact, "usage_percent", 80,
			`{"trigger":"tokens_above","threshold":150000}`, 190000, 155000, true, "due", false},
		{"usage and tokens: compaction-first to 155k over 150k still rotates", ConfirmRotate, "usage_percent", 80,
			`{"trigger":"tokens_above","threshold":150000}`, 190000, 155000, true, "rotated", false},
		{"usage and tokens: compacting under both averts it", ConfirmCompact, "usage_percent", 80,
			`{"trigger":"tokens_above","threshold":150000}`, 190000, 120000, true, "resolved", true},
		{"usage and age: compaction is refused and it stays due", ConfirmCompact, "usage_percent", 80,
			`{"trigger":"session_age","threshold":8}`, 190000, 100000, false, "due", false},
		{"usage and age: compaction-first is skipped and it rotates", ConfirmRotate, "usage_percent", 80,
			`{"trigger":"session_age","threshold":8}`, 190000, 100000, false, "rotated", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			originalHistory, originalPending := DefaultRotationHistoryStore, DefaultPendingRotationStore
			DefaultRotationHistoryStore = NewRotationHistoryStoreWithPath(filepath.Join(dir, "rotations.jsonl"))
			DefaultPendingRotationStore = NewPendingRotationStoreWithPath(filepath.Join(dir, "pending.jsonl"))
			t.Cleanup(func() { DefaultRotationHistoryStore, DefaultPendingRotationStore = originalHistory, originalPending })
			// The request as the coordinator's process stored it.
			now := time.Now().UTC()
			triggers := ""
			if tc.also != "" {
				triggers = fmt.Sprintf(`"triggers":[{"trigger":%q,"threshold":%g},%s],`, tc.trigger, tc.threshold, tc.also)
			}
			stored := fmt.Sprintf(`{"agent_id":%q,"session_name":"test","pane_id":"%%1","context_percent":%g,"created_at":%q,"timeout_at":%q,"work_dir":%q,%s"trigger":%q,"trigger_threshold":%g}`+"\n",
				agentID, float64(tc.before)/2000, now.Format(time.RFC3339Nano), now.Add(time.Hour).Format(time.RFC3339Nano), dir, triggers, tc.trigger, tc.threshold)
			if err := os.WriteFile(filepath.Join(dir, "pending.jsonl"), []byte(stored), 0o600); err != nil {
				t.Fatal(err)
			}

			monitor := NewContextMonitor(DefaultMonitorConfig())
			monitor.RegisterAgent(agentID, "%1", "claude-opus-4")
			monitor.UpdateFromRobotMode(agentID, usage(tc.before))
			spawner := &compactingPaneSpawner{MockPaneSpawner: NewMockPaneSpawner(), monitor: monitor, agentID: agentID, afterStatus: usage(tc.after)}
			spawner.panes = []tmux.Pane{{ID: "%1", Title: agentID, Type: tmux.AgentClaude}}
			cfg := config.DefaultContextRotationConfig()
			cfg.RotateThreshold = 0.95
			if !cfg.TryCompactFirst {
				t.Fatal("fixture must exercise the default compaction-first preference")
			}
			compactor := NewCompactor(monitor, CompactorConfig{MinReduction: 0.10, BuiltinTimeout: time.Millisecond, SummarizeTimeout: time.Millisecond})
			r := NewRotator(RotatorConfig{Monitor: monitor, Compactor: compactor, Spawner: spawner, Config: cfg})
			r.lifecycle = rotation.NewLifecycleCoordinator()
			if err := r.LoadPendingFromStore(); err != nil || !r.HasPendingRotation(agentID) {
				t.Fatalf("stored request did not load: %v", err)
			}

			result := r.ConfirmRotationContext(stdcontext.Background(), agentID, tc.action, 0)
			keys := spawner.sentKeys["%1"]
			if compacted := len(keys) > 0 && keys[0] == "/compact"; compacted != tc.wantCompacted {
				t.Fatalf("compaction attempted = %v, want %v (keys=%v result=%+v)", compacted, tc.wantCompacted, keys, result)
			}
			remaining, err := GetPendingRotationByID(agentID)
			if err != nil {
				t.Fatal(err)
			}
			switch tc.want {
			case "due":
				if result.Success || result.State != RotationStatePending || !result.RotationDue || len(spawner.spawnedPanes) != 0 ||
					!strings.Contains(result.Error, "rotation is still due") {
					t.Fatalf("result = %+v spawned=%v, want the rotation reported still due", result, spawner.spawnedPanes)
				}
				if !r.HasPendingRotation(agentID) || remaining == nil {
					t.Fatalf("unresolved request was cleared: memory=%v stored=%+v", r.HasPendingRotation(agentID), remaining)
				}
				if !tc.wantCompacted && (len(keys) != 0 || !strings.Contains(result.Error, "refusing to compact") ||
					!strings.Contains(result.Error, "choose rotate, postpone or ignore")) {
					t.Fatalf("compaction that cannot resolve the request: keys=%v result=%+v, want it refused before anything is sent", keys, result)
				}
			case "resolved":
				if !result.Success || result.State != RotationStateAborted || len(spawner.spawnedPanes) != 0 {
					t.Fatalf("result = %+v spawned=%v, want compaction to resolve the request", result, spawner.spawnedPanes)
				}
				if r.HasPendingRotation(agentID) || remaining != nil {
					t.Fatalf("resolved request stayed pending: %+v", remaining)
				}
			case "rotated":
				if len(spawner.spawnedPanes) != 1 || result.State == RotationStateAborted {
					t.Fatalf("result = %+v spawned=%v, want the rotation to go ahead", result, spawner.spawnedPanes)
				}
				if tc.wantCompacted && result.Method != RotationCompactionFailed {
					t.Fatalf("method = %s, want %s after an unresolving compaction", result.Method, RotationCompactionFailed)
				}
			}

			records, err := DefaultRotationHistoryStore.ReadAll()
			if err != nil {
				t.Fatal(err)
			}
			averted := 0
			for _, rec := range records {
				if rec.Averted {
					averted++
					if rec.ContextBefore != float64(tc.before)/2000 || rec.ContextAfter != float64(tc.after)/2000 {
						t.Fatalf("averted record = %+v", rec)
					}
				}
			}
			if want := map[bool]int{true: 1, false: 0}[tc.wantAverted]; averted != want {
				t.Fatalf("averted records = %d, want %d: %+v", averted, want, records)
			}
		})
	}
}

// MockPaneSpawner is a test double for PaneSpawner.
type MockPaneSpawner struct {
	spawnedPanes  []string
	killedPanes   []string
	killAttempts  []string
	sentKeys      map[string][]string
	sentBuffers   map[string][]string
	getPanesFor   []string
	panes         []tmux.Pane
	spawnError    error
	killError     error
	sendError     error
	sendPaneError map[string]error
	panesError    error
	getPanesFunc  func(string) ([]tmux.Pane, error)
}

func NewMockPaneSpawner() *MockPaneSpawner {
	return &MockPaneSpawner{
		sentKeys:    make(map[string][]string),
		sentBuffers: make(map[string][]string),
		panes:       []tmux.Pane{},
	}
}

func (m *MockPaneSpawner) SpawnAgent(session, agentType string, index int, variant string, workDir string) (string, error) {
	if m.spawnError != nil {
		return "", m.spawnError
	}
	paneID := "%new-pane"
	m.spawnedPanes = append(m.spawnedPanes, paneID)
	return paneID, nil
}

func (m *MockPaneSpawner) KillPane(paneID string) error {
	m.killAttempts = append(m.killAttempts, paneID)
	if m.killError != nil {
		return m.killError
	}
	m.killedPanes = append(m.killedPanes, paneID)
	return nil
}

func (m *MockPaneSpawner) SendKeys(paneID, text string, enter bool) error {
	if err := m.sendPaneError[paneID]; err != nil {
		return err
	}
	if m.sendError != nil {
		return m.sendError
	}
	m.sentKeys[paneID] = append(m.sentKeys[paneID], text)
	return nil
}

func (m *MockPaneSpawner) SendBuffer(paneID, text string, enter bool) error {
	if err := m.sendPaneError[paneID]; err != nil {
		return err
	}
	if m.sendError != nil {
		return m.sendError
	}
	m.sentBuffers[paneID] = append(m.sentBuffers[paneID], text)
	return nil
}

func (m *MockPaneSpawner) GetPanes(session string) ([]tmux.Pane, error) {
	m.getPanesFor = append(m.getPanesFor, session)
	if m.getPanesFunc != nil {
		return m.getPanesFunc(session)
	}
	if m.panesError != nil {
		return nil, m.panesError
	}
	return m.panes, nil
}

func TestNewRotator(t *testing.T) {
	t.Parallel()

	monitor := NewContextMonitor(DefaultMonitorConfig())
	spawner := NewMockPaneSpawner()

	cfg := RotatorConfig{
		Monitor: monitor,
		Spawner: spawner,
		Config:  config.DefaultContextRotationConfig(),
	}

	r := NewRotator(cfg)

	if r.monitor != monitor {
		t.Error("monitor not set correctly")
	}
	if r.spawner != spawner {
		t.Error("spawner not set correctly")
	}
	if r.compactor == nil {
		t.Error("compactor should be created automatically when monitor is provided")
	}
	if r.summary == nil {
		t.Error("summary generator should be created automatically")
	}
}

func TestRotateAgentFailureEmitsRotationAlert(t *testing.T) {
	tracker := alerts.GetGlobalTracker()
	clearAlertTracker(tracker)
	t.Cleanup(func() { clearAlertTracker(tracker) })

	monitor := NewContextMonitor(DefaultMonitorConfig())
	monitor.RegisterAgent("test__cc_1", "%0", "claude-opus-4")
	spawner := NewMockPaneSpawner()
	spawner.panesError = errors.New("tmux unavailable")
	r := NewRotator(RotatorConfig{
		Monitor: monitor,
		Spawner: spawner,
		Config:  config.DefaultContextRotationConfig(),
	})

	result := r.rotateAgent("test-session", "test__cc_1", "/tmp")
	if result.State != RotationStateFailed {
		t.Fatalf("rotation state = %s, want failed", result.State)
	}

	active := tracker.GetActive()
	if len(active) != 1 {
		t.Fatalf("active alerts = %d, want 1", len(active))
	}
	if active[0].Type != alerts.AlertRotationFailed {
		t.Errorf("alert type = %s, want %s", active[0].Type, alerts.AlertRotationFailed)
	}
	if active[0].Session != "test-session" {
		t.Errorf("alert session = %q, want test-session", active[0].Session)
	}
}

func TestRotateAgentSuccessEmitsCompletionAlert(t *testing.T) {
	savedDelay := MaxRotationDelay
	MaxRotationDelay = 5 * time.Millisecond
	t.Cleanup(func() { MaxRotationDelay = savedDelay })
	tracker := alerts.GetGlobalTracker()
	clearAlertTracker(tracker)
	t.Cleanup(func() { clearAlertTracker(tracker) })

	monitor := NewContextMonitor(DefaultMonitorConfig())
	monitor.RegisterAgent("test__cc_1", "%0", "claude-opus-4")
	monitor.RecordMessage("test__cc_1", 1000, 1000)
	spawner := NewMockPaneSpawner()
	spawner.panes = []tmux.Pane{{
		ID:    "%0",
		Title: "test__cc_1",
		Type:  tmux.AgentClaude,
	}}
	cfg := config.DefaultContextRotationConfig()
	cfg.TryCompactFirst = false
	r := NewRotator(RotatorConfig{Monitor: monitor, Spawner: spawner, Config: cfg})
	r.lifecycle = rotation.NewLifecycleCoordinator()

	result := r.rotateAgent("test-session", "test__cc_1", "/tmp")
	if !result.Success || result.State != RotationStateCompleted {
		t.Fatalf("rotation result = %+v, want completed success", result)
	}

	active := tracker.GetActive()
	if len(active) != 1 {
		t.Fatalf("active alerts = %d, want 1", len(active))
	}
	if active[0].Type != alerts.AlertRotationComplete {
		t.Errorf("alert type = %s, want %s", active[0].Type, alerts.AlertRotationComplete)
	}
	if active[0].Context["old_agent_id"] != "test__cc_1" {
		t.Errorf("old agent = %v, want test__cc_1", active[0].Context["old_agent_id"])
	}
	if active[0].Context["new_agent_id"] != result.NewAgentID {
		t.Errorf("new agent = %v, want %s", active[0].Context["new_agent_id"], result.NewAgentID)
	}
}

func TestRotateAgent_LongSessionResetsReplacementMonitorState(t *testing.T) {
	savedDelay := MaxRotationDelay
	MaxRotationDelay = 5 * time.Millisecond
	t.Cleanup(func() { MaxRotationDelay = savedDelay })
	monitor := NewContextMonitor(DefaultMonitorConfig())
	const agentID = "long-session__cc_1"
	monitor.RegisterAgent(agentID, "%0", "claude-opus-4")
	for i := 0; i < 200; i++ {
		monitor.RecordMessage(agentID, 1000, 1000)
	}

	spawner := NewMockPaneSpawner()
	spawner.panes = []tmux.Pane{{
		ID:    "%0",
		Title: agentID,
		Type:  tmux.AgentClaude,
	}}
	cfg := config.DefaultContextRotationConfig()
	cfg.RotateThreshold = 0.50
	cfg.TryCompactFirst = false
	r := NewRotator(RotatorConfig{Monitor: monitor, Spawner: spawner, Config: cfg})
	r.lifecycle = rotation.NewLifecycleCoordinator()

	result := r.rotateAgent("long-session", agentID, t.TempDir())
	if !result.Success || result.State != RotationStateCompleted {
		t.Fatalf("rotateAgent() = %+v, want a completed rotation", result)
	}

	replacement := monitor.GetState(result.NewAgentID)
	if replacement == nil {
		t.Fatal("replacement agent was not registered with the monitor")
	}
	if replacement.PaneID != result.NewPaneID {
		t.Errorf("replacement pane = %q, want %q", replacement.PaneID, result.NewPaneID)
	}
	if replacement.MessageCount != 0 || replacement.Estimate != nil {
		t.Errorf("replacement monitor state = %+v, want fresh context state", replacement)
	}
	if above := monitor.AgentsAboveThreshold(cfg.RotateThreshold * 100); len(above) != 0 {
		t.Fatalf("agents above the rotate threshold after rotation = %+v, want none (no immediate re-rotation)", above)
	}
}

func TestManualRotate_HandoffFailurePreservesOriginalAgent(t *testing.T) {
	savedDelay := MaxRotationDelay
	MaxRotationDelay = 5 * time.Millisecond
	t.Cleanup(func() { MaxRotationDelay = savedDelay })
	for _, cleanupFails := range []bool{false, true} {
		name := "cleanup_would_succeed"
		if cleanupFails {
			name = "cleanup_would_fail"
		}
		t.Run(name, func(t *testing.T) {
			monitor := NewContextMonitor(DefaultMonitorConfig())
			const agentID = "test__cc_1"
			monitor.RegisterAgent(agentID, "%0", "claude-opus-4")
			monitor.RecordMessage(agentID, 1000, 1000)
			monitor.UpdateFromRobotMode(agentID, `{"context_used":180000,"context_limit":200000}`)
			original := *monitor.GetState(agentID)

			spawner := NewMockPaneSpawner()
			spawner.panes = []tmux.Pane{{ID: "%0", Title: agentID, Type: tmux.AgentClaude}}
			spawner.sendPaneError = map[string]error{"%new-pane": errors.New("handoff paste failed")}
			if cleanupFails {
				spawner.killError = errors.New("replacement still running")
			}
			cfg := config.DefaultContextRotationConfig()
			cfg.TryCompactFirst = false
			r := NewRotator(RotatorConfig{Monitor: monitor, Spawner: spawner, Config: cfg})
			r.lifecycle = rotation.NewLifecycleCoordinator()

			result := r.ManualRotate("test", agentID, t.TempDir())
			if result.Success || result.State != RotationStateFailed || result.Method != RotationManual {
				t.Fatalf("ManualRotate() = %+v, want failed manual rotation", result)
			}
			if !strings.Contains(result.Error, "handoff paste failed") || !strings.Contains(result.Error, "original agent preserved") {
				t.Errorf("error = %q, want handoff failure and recovery information", result.Error)
			}
			if len(spawner.killAttempts) != 0 {
				t.Errorf("kill attempts = %v; an outcome-unknown handoff must preserve both panes", spawner.killAttempts)
			}
			if !strings.Contains(result.Error, "outcome is uncertain") {
				t.Errorf("error = %q, want uncertain handoff recovery information", result.Error)
			}
			if current := monitor.GetState(agentID); current == nil || *current != original {
				t.Errorf("original monitor state changed after failed handoff: %+v, want %+v", current, original)
			}
			if history := r.GetHistory(); len(history) != 0 {
				t.Errorf("successful rotation history = %+v, want none", history)
			}
		})
	}
}

func TestGetHistory(t *testing.T) {
	t.Parallel()

	r := NewRotator(RotatorConfig{
		Config: config.DefaultContextRotationConfig(),
	})

	history := r.GetHistory()
	if len(history) != 0 {
		t.Error("expected empty history initially")
	}
}

// ClearHistory clears the rotation history (test-only helper).
func (r *Rotator) ClearHistory() {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.history = make([]RotationEvent, 0)
}

func TestClearHistory(t *testing.T) {
	t.Parallel()

	r := NewRotator(RotatorConfig{
		Config: config.DefaultContextRotationConfig(),
	})

	// Manually add an event to history
	r.history = append(r.history, RotationEvent{
		SessionName: "test",
		OldAgentID:  "cc_1",
		NewAgentID:  "cc_1",
		Timestamp:   time.Now(),
	})

	if len(r.GetHistory()) != 1 {
		t.Error("expected 1 event in history")
	}

	r.ClearHistory()

	if len(r.GetHistory()) != 0 {
		t.Error("expected empty history after clear")
	}
}

func TestExtractAgentIndex(t *testing.T) {
	t.Parallel()

	tests := []struct {
		agentID string
		want    int
	}{
		{"myproject__cc_1", 1},
		{"myproject__cc_2", 2},
		{"myproject__cod_10", 10},
		{"myproject__gmi_3_variant", 3},
		{"myproject__cod_1_gpt_custom_2026@high", 1},
		{"myproject__cc_2_reviewer_42", 2},
		{"myproject__cc_2oops", 1},
		{"session__nested__cod_7_gpt_2026", 7},
		{"myproject__cc_-1", 1},
		{"invalid", 1},
		{"", 1},
	}

	for _, tt := range tests {
		t.Run(tt.agentID, func(t *testing.T) {
			t.Parallel()
			got := extractAgentIndex(tt.agentID)
			if got != tt.want {
				t.Errorf("extractAgentIndex(%q) = %d, want %d", tt.agentID, got, tt.want)
			}
		})
	}
}

func TestDeriveAgentTypeFromID(t *testing.T) {
	t.Parallel()

	tests := []struct {
		agentID string
		want    string
	}{
		{"myproject__cc_1", "claude"},
		{"myproject__cod_2", "codex"},
		{"myproject__gmi_3", "gemini"},
		{"myproject__cc_1_opus", "claude"},
		{"my__project__cursor_4", "cursor"},
		{"invalid", "unknown"},
		{"", "unknown"},
	}

	for _, tt := range tests {
		t.Run(tt.agentID, func(t *testing.T) {
			t.Parallel()
			got := deriveAgentTypeFromID(tt.agentID)
			if got != tt.want {
				t.Errorf("deriveAgentTypeFromID(%q) = %q, want %q", tt.agentID, got, tt.want)
			}
		})
	}
}

func TestAgentTypeShort(t *testing.T) {
	t.Parallel()

	tests := []struct {
		agentType string
		want      string
	}{
		{"claude", "cc"},
		{"Claude", "cc"},
		{"cc", "cc"},
		{"claude_code", "cc"},
		{"codex", "cod"},
		{"cod", "cod"},
		{"openai-codex", "cod"},
		{"gemini", "gmi"},
		{"gmi", "gmi"},
		{"google-gemini", "gmi"},
		{"ws", "windsurf"},
		{"ollama", "ollama"},
		{"unknown", "unknown"},
	}

	for _, tt := range tests {
		t.Run(tt.agentType, func(t *testing.T) {
			t.Parallel()
			got := agentTypeShort(tt.agentType)
			if got != tt.want {
				t.Errorf("agentTypeShort(%q) = %q, want %q", tt.agentType, got, tt.want)
			}
		})
	}
}

func TestAgentTypeLong(t *testing.T) {
	t.Parallel()

	tests := []struct {
		shortType string
		want      string
	}{
		{"cc", "claude"},
		{"claude_code", "claude"},
		{"cod", "codex"},
		{"openai-codex", "codex"},
		{"gmi", "gemini"},
		{"google-gemini", "gemini"},
		{"ws", "windsurf"},
		{"ollama", "ollama"},
		{"unknown", "unknown"},
	}

	for _, tt := range tests {
		t.Run(tt.shortType, func(t *testing.T) {
			t.Parallel()
			got := agentTypeLong(tt.shortType)
			if got != tt.want {
				t.Errorf("agentTypeLong(%q) = %q, want %q", tt.shortType, got, tt.want)
			}
		})
	}
}

func TestRotationResultFormatForDisplay(t *testing.T) {
	t.Parallel()

	successResult := &RotationResult{
		Success:       true,
		OldAgentID:    "test__cc_1",
		NewAgentID:    "test__cc_1",
		Method:        RotationThresholdExceeded,
		State:         RotationStateCompleted,
		SummaryTokens: 500,
		Duration:      5 * time.Second,
	}

	output := successResult.FormatForDisplay()
	if !strings.Contains(output, "✓") {
		t.Error("success output should contain checkmark")
	}
	if !strings.Contains(output, "test__cc_1") {
		t.Error("output should contain agent ID")
	}
	if !strings.Contains(output, "completed") {
		t.Error("output should contain state")
	}

	failResult := &RotationResult{
		Success:    false,
		OldAgentID: "test__cc_1",
		State:      RotationStateFailed,
		Error:      "test error",
	}

	output = failResult.FormatForDisplay()
	if !strings.Contains(output, "✗") {
		t.Error("failure output should contain X mark")
	}
	if !strings.Contains(output, "test error") {
		t.Error("output should contain error message")
	}
}

func TestManualRotate_NoMonitor(t *testing.T) {
	t.Parallel()

	r := NewRotator(RotatorConfig{
		Config: config.DefaultContextRotationConfig(),
	})

	result := r.ManualRotate("test-session", "test__cc_1", "/tmp")
	if result.Success {
		t.Error("expected failure when no monitor")
	}
	if !strings.Contains(result.Error, "no monitor") {
		t.Errorf("expected 'no monitor' error, got: %s", result.Error)
	}
	if result.Method != RotationManual {
		t.Errorf("expected RotationManual method, got: %s", result.Method)
	}
}

func TestManualRotate_NoSpawner(t *testing.T) {
	t.Parallel()

	monitor := NewContextMonitor(DefaultMonitorConfig())
	r := NewRotator(RotatorConfig{
		Monitor: monitor,
		Config:  config.DefaultContextRotationConfig(),
	})

	result := r.ManualRotate("test-session", "test__cc_1", "/tmp")
	if result.Success {
		t.Error("expected failure when no spawner")
	}
	if !strings.Contains(result.Error, "no spawner") {
		t.Errorf("expected 'no spawner' error, got: %s", result.Error)
	}
	if result.Method != RotationManual {
		t.Errorf("expected RotationManual method, got: %s", result.Method)
	}
}

// GH#251 phase 2: grok passes the rotation capability gate. The mock spawner's
// sendError makes the flow fail at the first post-admission lifecycle step
// (requesting the handoff summary), proving grok reaches the same rotation
// path claude does instead of being refused up front — while keeping the test
// fast and off any real tmux server.
func TestManualRotate_GrokPassesCapabilityGate(t *testing.T) {
	t.Parallel()

	monitor := NewContextMonitor(DefaultMonitorConfig())
	monitor.RegisterAgent("test__grok_1", "%7", "grok-build")
	monitor.RecordMessage("test__grok_1", 1000, 1000)

	spawner := NewMockPaneSpawner()
	spawner.panes = []tmux.Pane{{
		ID:       "%7",
		Title:    "test__grok_1",
		Type:     agent.AgentTypeGrok,
		NTMIndex: 1,
	}}
	spawner.sendError = errors.New("pane input unavailable in test")

	cfg := config.DefaultContextRotationConfig()
	cfg.TryCompactFirst = false // skip compaction wait loops; rotation path only
	r := NewRotator(RotatorConfig{
		Monitor: monitor,
		Spawner: spawner,
		Config:  cfg,
	})
	r.lifecycle = rotation.NewLifecycleCoordinator()
	result := r.ManualRotate("test", "test__grok_1", "/tmp")

	if result.Success || result.State != RotationStateFailed {
		t.Fatalf("ManualRotate() result = %+v, want post-admission failure", result)
	}
	if strings.Contains(result.Error, agent.GrokPhaseOneCapabilityHint) {
		t.Fatalf("ManualRotate() error = %q, grok must not be refused by the capability gate", result.Error)
	}
	if !strings.Contains(result.Error, "failed to request summary") {
		t.Fatalf("ManualRotate() error = %q, want summary-request failure past the capability gate", result.Error)
	}
	if len(spawner.spawnedPanes) != 0 {
		t.Fatalf("failed rotation spawned panes: %v", spawner.spawnedPanes)
	}
	if len(spawner.killedPanes) != 0 {
		t.Fatalf("failed rotation killed panes: %v", spawner.killedPanes)
	}
}

// GH#251 phase 2: grok relaunch is first-class — the spawner resolves a real
// launch command (config override or the official autonomous default) instead
// of failing closed with an empty command. SpawnAgent itself is not driven
// here because it would create a real tmux pane.
func TestDefaultPaneSpawnerGrokCommand(t *testing.T) {
	t.Parallel()

	spawner := NewDefaultPaneSpawner(nil)
	if got := spawner.getAgentCommand("grok-build"); got != config.DefaultAgentTemplates().Grok {
		t.Fatalf("getAgentCommand(grok-build) = %q, want default Grok template", got)
	}

	cfg := &config.Config{}
	cfg.Agents.Grok = "/opt/bin/grok --always-approve --model grok-4"
	custom := NewDefaultPaneSpawner(cfg)
	if got := custom.getAgentCommand("xai_grok_build"); got != cfg.Agents.Grok {
		t.Fatalf("getAgentCommand(xai_grok_build) = %q, want configured %q", got, cfg.Agents.Grok)
	}
}

func TestDefaultPaneSpawnerGetAgentCommand(t *testing.T) {
	t.Parallel()

	// Without config
	spawner := NewDefaultPaneSpawner(nil)
	defaults := config.DefaultAgentTemplates()

	tests := []struct {
		agentType string
		want      string
	}{
		{"claude", defaults.Claude},
		{"claude_code", defaults.Claude},
		{"codex", defaults.Codex},
		{"openai-codex", defaults.Codex},
		{"gemini", defaults.Gemini},
		{"google-gemini", defaults.Gemini},
		{"ws", defaults.Windsurf},
		{"ollama", defaults.Ollama},
		{"oc", defaults.Opencode},
	}

	for _, tt := range tests {
		t.Run(tt.agentType, func(t *testing.T) {
			got := spawner.getAgentCommand(tt.agentType)
			if got != tt.want {
				t.Errorf("getAgentCommand(%q) = %q, want %q", tt.agentType, got, tt.want)
			}
		})
	}

	// With custom config
	cfg := &config.Config{}
	cfg.Agents.Claude = "custom-claude"
	cfg.Agents.Codex = "custom-codex"
	cfg.Agents.Gemini = "custom-gemini"
	cfg.Agents.Cursor = "custom-cursor"
	cfg.Agents.Windsurf = "custom-windsurf"
	cfg.Agents.Aider = "custom-aider"
	cfg.Agents.Ollama = "custom-ollama"

	spawner2 := NewDefaultPaneSpawner(cfg)

	if got := spawner2.getAgentCommand("claude"); got != "custom-claude" {
		t.Errorf("expected custom-claude, got %q", got)
	}
	if got := spawner2.getAgentCommand("codex"); got != "custom-codex" {
		t.Errorf("expected custom-codex, got %q", got)
	}
	if got := spawner2.getAgentCommand("gemini"); got != "custom-gemini" {
		t.Errorf("expected custom-gemini, got %q", got)
	}
	if got := spawner2.getAgentCommand("cursor"); got != "custom-cursor" {
		t.Errorf("expected custom-cursor, got %q", got)
	}
	if got := spawner2.getAgentCommand("ws"); got != "custom-windsurf" {
		t.Errorf("expected custom-windsurf, got %q", got)
	}
	if got := spawner2.getAgentCommand("aider"); got != "custom-aider" {
		t.Errorf("expected custom-aider, got %q", got)
	}
	if got := spawner2.getAgentCommand("ollama"); got != "custom-ollama" {
		t.Errorf("expected custom-ollama, got %q", got)
	}
}

func TestSendCompactionCommandToPane_UsesBufferForPrompts(t *testing.T) {
	t.Parallel()

	spawner := NewMockPaneSpawner()
	cmd := CompactionCommand{
		Command:  CompactionPromptTemplate,
		IsPrompt: true,
	}

	if err := sendCompactionCommandToPane(spawner, "%1", cmd); err != nil {
		t.Fatalf("sendCompactionCommandToPane() error = %v", err)
	}

	if got := len(spawner.sentBuffers["%1"]); got != 1 {
		t.Fatalf("buffer sends = %d, want 1", got)
	}
	if got := len(spawner.sentKeys["%1"]); got != 0 {
		t.Fatalf("key sends = %d, want 0", got)
	}
	if got := spawner.sentBuffers["%1"][0]; got != CompactionPromptTemplate {
		t.Fatalf("buffer payload mismatch: got %q", got)
	}
}

func TestSendCompactionCommandToPane_UsesKeysForCommands(t *testing.T) {
	t.Parallel()

	spawner := NewMockPaneSpawner()
	cmd := CompactionCommand{
		Command: "/compact",
	}

	if err := sendCompactionCommandToPane(spawner, "%2", cmd); err != nil {
		t.Fatalf("sendCompactionCommandToPane() error = %v", err)
	}

	if got := len(spawner.sentKeys["%2"]); got != 1 {
		t.Fatalf("key sends = %d, want 1", got)
	}
	if got := len(spawner.sentBuffers["%2"]); got != 0 {
		t.Fatalf("buffer sends = %d, want 0", got)
	}
	if got := spawner.sentKeys["%2"][0]; got != "/compact" {
		t.Fatalf("key payload mismatch: got %q", got)
	}
}

func TestSendRotationPrompt_UsesBuffer(t *testing.T) {
	t.Parallel()

	spawner := NewMockPaneSpawner()
	prompt := SummaryPromptTemplate

	if err := sendRotationPrompt(spawner, "%3", prompt); err != nil {
		t.Fatalf("sendRotationPrompt() error = %v", err)
	}

	if got := len(spawner.sentBuffers["%3"]); got != 1 {
		t.Fatalf("buffer sends = %d, want 1", got)
	}
	if got := len(spawner.sentKeys["%3"]); got != 0 {
		t.Fatalf("key sends = %d, want 0", got)
	}
	if got := spawner.sentBuffers["%3"][0]; got != prompt {
		t.Fatalf("buffer payload mismatch: got %q", got)
	}
}

func TestTryCompaction_PreservesHistoryWhenNativeCommandDoesNotReduceUsage(t *testing.T) {
	monitor := NewContextMonitor(DefaultMonitorConfig())
	monitor.RegisterAgent("test__cc_1", "%0", "claude-opus-4")
	monitor.RecordMessage("test__cc_1", 500, 500)

	spawner := NewMockPaneSpawner()
	compactor := NewCompactor(monitor, CompactorConfig{
		MinReduction:     0.10,
		BuiltinTimeout:   time.Millisecond,
		SummarizeTimeout: time.Millisecond,
	})

	r := NewRotator(RotatorConfig{
		Monitor:   monitor,
		Spawner:   spawner,
		Compactor: compactor,
		Config:    config.DefaultContextRotationConfig(),
	})

	result := r.tryCompactionContext(stdcontext.Background(), "", "test__cc_1", "%0", tmux.AgentClaude)
	if result == nil {
		t.Fatal("expected compaction result, got nil")
	}
	if result.Success {
		t.Fatal("expected compaction to fail without any context reduction")
	}
	if result.Method != CompactionFailed {
		t.Fatalf("Method = %s, want %s", result.Method, CompactionFailed)
	}
	if !strings.Contains(result.Error, "exhausted") {
		t.Fatalf("Error = %q, want exhausted message", result.Error)
	}

	if got := spawner.sentKeys["%0"]; len(got) != 1 || got[0] != "/compact" {
		t.Fatalf("sentKeys = %#v, want only native /compact", got)
	}
	if got := len(spawner.sentBuffers["%0"]); got != 0 {
		t.Fatalf("buffer sends = %d, want no extra summary turn", got)
	}
}

// =============================================================================
// ToPendingRotation / FromPendingRotation
// =============================================================================

func TestToPendingRotation(t *testing.T) {
	t.Parallel()

	now := time.Now()
	timeout := now.Add(5 * time.Minute)

	stored := &StoredPendingRotation{
		AgentID:        "agent-1",
		SessionName:    "session-1",
		PaneID:         "pane-1",
		ContextPercent: 85.5,
		CreatedAt:      now,
		TimeoutAt:      timeout,
		WorkDir:        "/data/project",
	}

	pending := stored.ToPendingRotation()

	if pending.AgentID != stored.AgentID {
		t.Errorf("AgentID = %q, want %q", pending.AgentID, stored.AgentID)
	}
	if pending.SessionName != stored.SessionName {
		t.Errorf("SessionName = %q, want %q", pending.SessionName, stored.SessionName)
	}
	if pending.PaneID != stored.PaneID {
		t.Errorf("PaneID = %q, want %q", pending.PaneID, stored.PaneID)
	}
	if pending.ContextPercent != stored.ContextPercent {
		t.Errorf("ContextPercent = %f, want %f", pending.ContextPercent, stored.ContextPercent)
	}
	if !pending.CreatedAt.Equal(stored.CreatedAt) {
		t.Errorf("CreatedAt mismatch")
	}
	if !pending.TimeoutAt.Equal(stored.TimeoutAt) {
		t.Errorf("TimeoutAt mismatch")
	}
	if pending.WorkDir != stored.WorkDir {
		t.Errorf("WorkDir = %q, want %q", pending.WorkDir, stored.WorkDir)
	}
}

func TestFromPendingRotation(t *testing.T) {
	t.Parallel()

	now := time.Now()
	timeout := now.Add(10 * time.Minute)

	pending := &PendingRotation{
		AgentID:        "agent-2",
		SessionName:    "session-2",
		PaneID:         "pane-2",
		ContextPercent: 92.0,
		CreatedAt:      now,
		TimeoutAt:      timeout,
		WorkDir:        "/home/user/project",
	}

	stored := FromPendingRotation(pending)

	if stored.AgentID != pending.AgentID {
		t.Errorf("AgentID = %q, want %q", stored.AgentID, pending.AgentID)
	}
	if stored.ContextPercent != pending.ContextPercent {
		t.Errorf("ContextPercent = %f, want %f", stored.ContextPercent, pending.ContextPercent)
	}
	if !stored.TimeoutAt.Equal(pending.TimeoutAt) {
		t.Errorf("TimeoutAt = %v, want %v", stored.TimeoutAt, pending.TimeoutAt)
	}
}

func TestEnqueuePendingRotationRecordsSessionAndWorkDir(t *testing.T) {
	oldStore := DefaultPendingRotationStore
	DefaultPendingRotationStore = NewPendingRotationStoreWithPath(filepath.Join(t.TempDir(), "pending.jsonl"))
	t.Cleanup(func() {
		DefaultPendingRotationStore = oldStore
	})

	monitor := NewContextMonitor(DefaultMonitorConfig())
	spawner := NewMockPaneSpawner()
	spawner.panes = []tmux.Pane{{ID: "%0", Title: "test__cc_1", Type: tmux.AgentClaude}}
	monitor.RegisterAgent("test__cc_1", "%0", "claude-opus-4")

	r := NewRotator(RotatorConfig{
		Monitor: monitor,
		Spawner: spawner,
		Config:  config.DefaultContextRotationConfig(),
	})

	if enqueued := r.EnqueuePendingRotation("test-session", "test__cc_1", "%0", 96, nil, "/tmp/project"); enqueued == nil {
		t.Fatal("EnqueuePendingRotation returned nil")
	}
	if !r.HasPendingRotation("test__cc_1") {
		t.Fatal("expected pending rotation to be tracked in memory")
	}

	pending := r.GetPendingRotation("test__cc_1")
	if pending == nil {
		t.Fatal("expected pending rotation to be retrievable")
	}
	if pending.SessionName != "test-session" {
		t.Fatalf("pending session = %q, want %q", pending.SessionName, "test-session")
	}
	if pending.WorkDir != "/tmp/project" {
		t.Fatalf("pending workdir = %q, want %q", pending.WorkDir, "/tmp/project")
	}
}

func TestConfirmRotation_PostponeUpdatesTimeout(t *testing.T) {
	oldStore := DefaultPendingRotationStore
	DefaultPendingRotationStore = NewPendingRotationStoreWithPath(filepath.Join(t.TempDir(), "pending.jsonl"))
	t.Cleanup(func() {
		DefaultPendingRotationStore = oldStore
	})

	r := NewRotator(RotatorConfig{})
	originalTimeout := time.Now().Add(2 * time.Minute)
	r.pending["agent-1"] = &PendingRotation{
		AgentID:     "agent-1",
		SessionName: "test-session",
		TimeoutAt:   originalTimeout,
	}

	result := r.ConfirmRotationContext(stdcontext.Background(), "agent-1", ConfirmPostpone, 10)
	if !result.Success {
		t.Fatalf("ConfirmRotation(postpone) success = false, error = %q", result.Error)
	}
	if result.State != RotationStatePending {
		t.Fatalf("ConfirmRotation(postpone) state = %s, want %s", result.State, RotationStatePending)
	}

	pending := r.GetPendingRotation("agent-1")
	if pending == nil {
		t.Fatal("expected pending rotation to remain after postpone")
	}
	if !pending.TimeoutAt.After(originalTimeout) {
		t.Fatalf("postponed timeout = %s, want after %s", pending.TimeoutAt, originalTimeout)
	}
}

func TestConfirmRotation_CompactWithoutPaneKeepsPending(t *testing.T) {
	t.Parallel()

	r := NewRotator(RotatorConfig{})
	r.pending["agent-1"] = &PendingRotation{
		AgentID:     "agent-1",
		SessionName: "test-session",
	}

	result := r.ConfirmRotationContext(stdcontext.Background(), "agent-1", ConfirmCompact, 0)
	if result.State != RotationStateFailed {
		t.Fatalf("ConfirmRotation(compact) state = %s, want %s", result.State, RotationStateFailed)
	}
	if !strings.Contains(result.Error, "pane ID unknown") {
		t.Fatalf("ConfirmRotation(compact) error = %q", result.Error)
	}
	if !r.HasPendingRotation("agent-1") {
		t.Fatal("expected pending rotation to remain when compaction cannot run")
	}
}

// GH#251 phase 2: a grok pane behind an operator-selected custom title now
// passes the ConfirmRotation capability admission for both rotate and compact,
// so the pending entry is consumed and the action proceeds — the same path a
// claude pane takes. The rotate case fails afterwards for a non-capability
// reason (agent not registered in the monitor) so it stays fast and mutation
// free; the compact case runs to a real compaction attempt against the fakes.
func TestConfirmRotation_CustomTitleGrokAdmitted(t *testing.T) {
	oldStore := DefaultPendingRotationStore
	DefaultPendingRotationStore = NewPendingRotationStoreWithPath(filepath.Join(t.TempDir(), "pending.jsonl"))
	t.Cleanup(func() {
		DefaultPendingRotationStore = oldStore
	})

	t.Run("rotate", func(t *testing.T) {
		spawner := NewMockPaneSpawner()
		spawner.panes = []tmux.Pane{{
			ID: "%7", Index: 7, Title: "operator-selected-title", Type: tmux.AgentGrok,
		}}
		r := NewRotator(RotatorConfig{
			Monitor: NewContextMonitor(DefaultMonitorConfig()),
			Spawner: spawner,
			Config:  config.DefaultContextRotationConfig(),
		})
		r.lifecycle = rotation.NewLifecycleCoordinator()
		r.pending["operator-selected-title"] = &PendingRotation{
			AgentID: "operator-selected-title", SessionName: "test-session", PaneID: "%7",
		}

		result := r.ConfirmRotationContext(stdcontext.Background(), "operator-selected-title", ConfirmRotate, 0)
		if strings.Contains(result.Error, agent.GrokPhaseOneCapabilityHint) {
			t.Fatalf("ConfirmRotation(rotate) error = %q, grok must not be refused by the capability gate", result.Error)
		}
		if result.State != RotationStateFailed || !strings.Contains(result.Error, "agent not found in monitor") {
			t.Fatalf("ConfirmRotation(rotate) result = %+v, want post-admission monitor failure", result)
		}
		if !r.HasPendingRotation("operator-selected-title") {
			t.Fatal("ConfirmRotation(rotate) lost pending state after failed execution")
		}
		if len(spawner.sentKeys) != 0 || len(spawner.sentBuffers) != 0 || len(spawner.spawnedPanes) != 0 || len(spawner.killedPanes) != 0 {
			t.Fatalf("ConfirmRotation(rotate) mutated panes on early failure: %+v", spawner)
		}
	})

	t.Run("compact", func(t *testing.T) {
		monitor := NewContextMonitor(DefaultMonitorConfig())
		monitor.RegisterAgent("operator-selected-title", "%7", "grok-3")
		monitor.RecordMessage("operator-selected-title", 1000, 1000)
		spawner := NewMockPaneSpawner()
		spawner.panes = []tmux.Pane{{
			ID: "%7", Index: 7, Title: "operator-selected-title", Type: tmux.AgentGrok,
		}}
		r := NewRotator(RotatorConfig{
			Monitor: monitor,
			Compactor: NewCompactor(monitor, CompactorConfig{
				MinReduction:     0.10,
				BuiltinTimeout:   time.Millisecond,
				SummarizeTimeout: time.Millisecond,
			}),
			Spawner: spawner,
			Config:  config.DefaultContextRotationConfig(),
		})
		r.lifecycle = rotation.NewLifecycleCoordinator()
		r.pending["operator-selected-title"] = &PendingRotation{
			AgentID: "operator-selected-title", SessionName: "test-session", PaneID: "%7",
		}

		result := r.ConfirmRotationContext(stdcontext.Background(), "operator-selected-title", ConfirmCompact, 0)
		if strings.Contains(result.Error, agent.GrokPromptDeliveryCapabilityHint) {
			t.Fatalf("ConfirmRotation(compact) error = %q, grok must not be refused by the capability gate", result.Error)
		}
		if !r.HasPendingRotation("operator-selected-title") {
			t.Fatal("ConfirmRotation(compact) lost pending state for unsupported native compaction")
		}
		if result.Success || !strings.Contains(result.Error, "no compaction commands") || len(spawner.sentBuffers["%7"]) != 0 {
			t.Fatalf("unsupported native compaction changed the conversation: result=%+v buffers=%v", result, spawner.sentBuffers)
		}
		if len(spawner.spawnedPanes) != 0 || len(spawner.killedPanes) != 0 {
			t.Fatalf("ConfirmRotation(compact) spawned/killed panes: %+v", spawner)
		}
	})

	t.Run("compact fenced by lifecycle lease", func(t *testing.T) {
		monitor := NewContextMonitor(DefaultMonitorConfig())
		monitor.RegisterAgent("operator-selected-title", "%7", "claude-opus-4")
		monitor.RecordMessage("operator-selected-title", 1000, 1000)
		spawner := NewMockPaneSpawner()
		spawner.panes = []tmux.Pane{{
			ID: "%7", Index: 7, Title: "operator-selected-title", Type: tmux.AgentClaude,
		}}
		r := NewRotator(RotatorConfig{
			Monitor:   monitor,
			Compactor: NewCompactor(monitor, DefaultCompactorConfig()),
			Spawner:   spawner,
			Config:    config.DefaultContextRotationConfig(),
		})
		r.lifecycle = rotation.NewLifecycleCoordinator()
		held, err := r.lifecycle.Acquire("%7", "auth-restart", "op-1", "auth_restart")
		if err != nil {
			t.Fatalf("Acquire competing lease: %v", err)
		}
		defer func() { _ = r.lifecycle.Abort(held, "cleanup") }()

		r.pending["operator-selected-title"] = &PendingRotation{
			AgentID: "operator-selected-title", SessionName: "test-session", PaneID: "%7",
		}
		result := r.ConfirmRotationContext(stdcontext.Background(), "operator-selected-title", ConfirmCompact, 0)
		if result.Success || result.State != RotationStateFailed || !strings.Contains(result.Error, "pane lifecycle lease conflict") {
			t.Fatalf("ConfirmCompact bypassed active lifecycle lease: %+v", result)
		}
		if len(spawner.sentKeys) != 0 || len(spawner.sentBuffers) != 0 {
			t.Fatalf("ConfirmCompact mutated pane while lease held: %+v", spawner)
		}
	})
}

func TestPendingRotationRoundTrip(t *testing.T) {
	t.Parallel()

	now := time.Now().Truncate(time.Second) // Truncate for comparison safety
	timeout := now.Add(30 * time.Minute)

	original := &PendingRotation{
		AgentID:        "round-trip-agent",
		SessionName:    "round-trip-session",
		PaneID:         "round-trip-pane",
		ContextPercent: 77.3,
		CreatedAt:      now,
		TimeoutAt:      timeout,
		WorkDir:        "/tmp/round-trip",
	}

	stored := FromPendingRotation(original)
	restored := stored.ToPendingRotation()

	if restored.AgentID != original.AgentID {
		t.Errorf("AgentID mismatch after round trip")
	}
	if restored.SessionName != original.SessionName {
		t.Errorf("SessionName mismatch after round trip")
	}
	if restored.ContextPercent != original.ContextPercent {
		t.Errorf("ContextPercent mismatch after round trip")
	}
	if restored.WorkDir != original.WorkDir {
		t.Errorf("WorkDir mismatch after round trip")
	}
}
