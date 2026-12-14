package robot

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"
)

func TestPrintAttentionMailRecipientBaselinesAndRearms(t *testing.T) {
	feed := newTestAttentionFeed(t)
	project, other := t.TempDir(), t.TempDir()
	calls := 0
	var old, arrived AttentionEvent
	refresh := func(ctx context.Context, target *AttentionFeed) (string, error) {
		if target != feed || ctx.Err() != nil {
			t.Fatalf("wrong feed or canceled refresh context")
		}
		calls++
		if calls == 1 {
			old = feed.PublishMailPending(project, "sender", "BlueLake", "already unread", 1, "")
		} else {
			feed.PublishMailPending(other, "sender", "BlueLake", "other project", calls, "")
			feed.PublishMailPending(project, "sender", "RedHill", "other recipient", calls, "")
			arrived = feed.PublishMailPending(project, "sender", "BlueLake", "new mail", calls, "")
		}
		return project, nil
	}
	opts := AttentionOptions{Feed: feed, SinceCursor: -1, MailTo: "BlueLake", RefreshMail: refresh,
		Condition: WaitConditionMailPending, Timeout: time.Second, PollInterval: time.Millisecond}
	first, code := captureAttentionReplayResponse(t, opts)
	if code != 0 || calls != 2 || first.TriggerEvent == nil || first.TriggerEvent.Cursor != arrived.Cursor ||
		first.CursorInfo.StartCursor != old.Cursor || first.Digest == nil || first.Digest.EventCount != 1 {
		t.Fatalf("start-from-now did not baseline old unread mail: calls=%d code=%d output=%+v", calls, code, first)
	}
	if !strings.Contains(first.CursorInfo.NextCommand, "--attention-mail-to='BlueLake'") {
		t.Fatalf("continuation lost recipient: %s", first.CursorInfo.NextCommand)
	}
	// An explicit continuation must observe mail arriving between invocations,
	// without taking a new baseline that swallows it.
	opts.SinceCursor = first.CursorInfo.EndCursor
	second, code := captureAttentionReplayResponse(t, opts)
	if code != 0 || calls != 3 || second.TriggerEvent == nil || second.TriggerEvent.Cursor != arrived.Cursor ||
		second.CursorInfo.StartCursor != first.CursorInfo.EndCursor || second.Digest == nil || second.Digest.EventCount != 1 {
		t.Fatalf("explicit continuation lost newly observed mail: calls=%d code=%d output=%+v", calls, code, second)
	}
}

func TestPrintAttentionMailRecipientFailurePreservesUndeliveredCursor(t *testing.T) {
	for _, failure := range []string{"inbox", "missing project", "changed project"} {
		t.Run(failure, func(t *testing.T) {
			feed := newTestAttentionFeed(t)
			project, other := t.TempDir(), t.TempDir()
			start := feed.Append(waitStateActionEvent(0))
			calls := 0
			refresh := func(context.Context, *AttentionFeed) (string, error) {
				calls++
				if failure == "inbox" {
					return "", errors.New("inbox unavailable")
				}
				if failure == "missing project" {
					return "", nil
				}
				if calls == 1 {
					feed.PublishMailPending(project, "sender", "OtherAgent", "not this recipient", 1, "")
					return project, nil
				}
				feed.PublishMailPending(other, "sender", "BlueLake", "changed scope", 2, "")
				return other, nil
			}
			opts := AttentionOptions{Feed: feed, SinceCursor: start.Cursor, MailTo: "BlueLake", RefreshMail: refresh,
				Condition: WaitConditionMailPending, Timeout: time.Second, PollInterval: time.Millisecond}
			out, code := captureAttentionReplayResponse(t, opts)
			if code != 1 || out.Success || out.ErrorCode != ErrCodeInternalError || out.WakeReason != "error" ||
				out.CursorInfo.StartCursor != start.Cursor || out.CursorInfo.EndCursor != start.Cursor ||
				out.CursorInfo.NextCommand != buildAttentionNextCommand(opts, start.Cursor) {
				t.Fatalf("failed inbox observation consumed undelivered events: code=%d output=%+v", code, out)
			}
		})
	}
}

func TestPrintAttentionMailRecipientRefreshHonorsWaitDeadline(t *testing.T) {
	feed := newTestAttentionFeed(t)
	start := feed.Append(waitStateActionEvent(0))
	opts := AttentionOptions{Feed: feed, SinceCursor: start.Cursor, MailTo: "BlueLake", Condition: WaitConditionMailPending,
		Timeout: 30 * time.Millisecond, TimeoutSet: true, PollInterval: time.Millisecond,
		RefreshMail: func(ctx context.Context, _ *AttentionFeed) (string, error) {
			<-ctx.Done()
			return "", ctx.Err()
		},
	}
	out, code := captureAttentionReplayResponse(t, opts)
	if code != 1 || out.Success || out.ErrorCode != ErrCodeTimeout || out.WakeReason != "timeout" ||
		out.CursorInfo.EndCursor != start.Cursor || out.WaitedSeconds > 1 {
		t.Fatalf("inbox request exceeded the wait budget or consumed its cursor: code=%d output=%+v", code, out)
	}
}

func TestAttentionMailRecipientRequiresProjectBeforeConsumingReplay(t *testing.T) {
	feed := newTestAttentionFeed(t)
	project := t.TempDir()
	start := feed.Append(waitStateActionEvent(0))
	want := feed.PublishMailPending(project, "sender", "BlueLake", "selected unread", 1, "")
	progress := &attentionWaitState{mailTo: "BlueLake"}
	failed := checkAttentionConditionsWithFeedAndState(feed, []string{WaitConditionMailPending}, start.Cursor, "", "", progress)
	if failed.Met || failed.ReplayError == nil || failed.NextCursor != start.Cursor {
		t.Fatalf("unscoped recipient consumed replay: %+v", failed)
	}
	progress.resolveProject = func() (string, error) { return project, nil }
	recovered := checkAttentionConditionsWithFeedAndState(feed, []string{WaitConditionMailPending}, failed.NextCursor, "", "", progress)
	if !recovered.Met || recovered.ReplayError != nil || recovered.TriggerEvent == nil || recovered.TriggerEvent.Cursor != want.Cursor {
		t.Fatalf("retry from retained cursor lost selected mail: %+v", recovered)
	}
}

func TestGetWaitMailRecipientRefreshBaselineAndExplicitCursor(t *testing.T) {
	if runIsolatedRobotTest(t) {
		return
	}
	isolateSpawnIdentityStorage(t)
	project := tempDirCanonical(t)
	useColdStartWaitTmux(t, project)
	for _, mode := range []string{"omitted", "now", "explicit zero"} {
		t.Run(mode, func(t *testing.T) {
			feed := newTestAttentionFeed(t)
			SetAttentionFeed(feed)
			t.Cleanup(func() { SetAttentionFeed(nil) })
			calls := 0
			var selected AttentionEvent
			opts := WaitOptions{Session: "cold-wait", Condition: WaitConditionMailPending, MailTo: "BlueLake",
				Timeout: 2 * time.Second, PollInterval: time.Millisecond,
				RefreshMail: func(context.Context, *AttentionFeed) (string, error) {
					calls++
					feed.PublishMailPending(project, "sender", "RedHill", "other recipient", calls, "")
					selected = feed.PublishMailPending(project, "sender", "BlueLake", "selected recipient", calls, "")
					return project, nil
				},
			}
			if mode == "now" {
				opts.SinceCursor, opts.SinceCursorSet = -1, true
			} else if mode == "explicit zero" {
				opts.SinceCursorSet = true
			}
			out, code := GetWaitContext(t.Context(), opts)
			wantCalls := 2
			if mode == "explicit zero" {
				wantCalls = 1
			}
			if code != 0 || !out.Success || calls != wantCalls || out.WakePayload == nil || out.WakePayload.TriggerEvent == nil ||
				out.WakePayload.TriggerEvent.Cursor != selected.Cursor || out.CursorInfo == nil || out.CursorInfo.NextCursor != selected.Cursor {
				t.Fatalf("wait recipient/baseline mismatch: mode=%s calls=%d code=%d output=%+v", mode, calls, code, out)
			}
		})
	}
}

func TestGetWaitMailRecipientInterruptedRefreshRetainsPartialWitness(t *testing.T) {
	if runIsolatedRobotTest(t) {
		return
	}
	isolateSpawnIdentityStorage(t)
	project := tempDirCanonical(t)
	useColdStartWaitTmux(t, project)
	for _, mode := range []string{"timeout", "canceled"} {
		t.Run(mode, func(t *testing.T) {
			feed := newTestAttentionFeed(t)
			SetAttentionFeed(feed)
			t.Cleanup(func() { SetAttentionFeed(nil) })
			start := feed.Append(waitStateActionEvent(0))
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			calls := 0
			opts := WaitOptions{Session: "cold-wait", MailTo: "BlueLake",
				Condition:   WaitConditionMailPending + "," + WaitConditionMailAckRequired,
				SinceCursor: start.Cursor, SinceCursorSet: true, Timeout: 100 * time.Millisecond, PollInterval: time.Millisecond,
				RefreshMail: func(ctx context.Context, _ *AttentionFeed) (string, error) {
					calls++
					if calls == 1 {
						feed.PublishMailPending(project, "sender", "BlueLake", "partial witness", 1, "")
						return project, nil
					}
					if mode == "canceled" {
						cancel()
					}
					<-ctx.Done()
					return "", ctx.Err()
				},
			}
			out, code := GetWaitContext(ctx, opts)
			wantCode := ErrCodeTimeout
			if mode == "canceled" {
				wantCode = "CANCELED"
			}
			if code != 1 || out.Success || out.ErrorCode != wantCode || calls != 2 || out.CursorInfo == nil ||
				out.CursorInfo.NextCursor != start.Cursor || out.WakePayload != nil {
				t.Fatalf("interrupted refresh discarded partial event evidence: calls=%d code=%d output=%+v", calls, code, out)
			}
			opts.SinceCursor, opts.Timeout = out.CursorInfo.NextCursor, time.Second
			opts.RefreshMail = func(context.Context, *AttentionFeed) (string, error) {
				feed.PublishMailAckRequired(project, "sender", "BlueLake", "second witness", 2, "")
				return project, nil
			}
			retry, code := GetWaitContext(t.Context(), opts)
			if code != 0 || !retry.Success || retry.WakePayload == nil {
				t.Fatalf("retry lost earlier mail witness: code=%d output=%+v", code, retry)
			}
		})
	}
}

func TestGetWaitMailRecipientRefreshFailurePreservesCursor(t *testing.T) {
	if runIsolatedRobotTest(t) {
		return
	}
	isolateSpawnIdentityStorage(t)
	project := tempDirCanonical(t)
	useColdStartWaitTmux(t, project)
	feed := newTestAttentionFeed(t)
	SetAttentionFeed(feed)
	t.Cleanup(func() { SetAttentionFeed(nil) })
	start := feed.Append(waitStateActionEvent(0))
	feed.PublishMailPending(project, "sender", "BlueLake", "not yet delivered", 1, "")
	for _, tc := range []struct {
		name   string
		cursor int64
		set    bool
		want   int64
	}{
		{name: "omitted cursor retains start-from-now", want: -1},
		{name: "explicit start-from-now", cursor: -1, set: true, want: -1},
		{name: "explicit zero retains full replay", set: true, want: 0},
		{name: "explicit continuation", cursor: start.Cursor, set: true, want: start.Cursor},
	} {
		t.Run(tc.name, func(t *testing.T) {
			out, code := GetWaitContext(t.Context(), WaitOptions{
				Session: "cold-wait", Condition: WaitConditionMailPending, MailTo: "BlueLake",
				SinceCursor: tc.cursor, SinceCursorSet: tc.set, Timeout: time.Second, PollInterval: time.Millisecond,
				RefreshMail: func(context.Context, *AttentionFeed) (string, error) { return "", errors.New("inbox unavailable") },
			})
			if code != 1 || out.Success || out.ErrorCode != ErrCodeInternalError || out.CursorInfo == nil ||
				out.CursorInfo.ObservedCursor != tc.want || out.CursorInfo.NextCursor != tc.want || out.WakePayload != nil {
				t.Fatalf("inbox failure changed retry semantics: want cursor=%d code=%d output=%+v", tc.want, code, out)
			}
		})
	}
}

func TestPrintAttentionMailRecipientScopesWakeAndDigest(t *testing.T) {
	for _, session := range []string{"", "cold-attention"} {
		for _, condition := range []string{WaitConditionMailPending, WaitConditionMailAckRequired, WaitConditionAttention, WaitConditionActionRequired} {
			t.Run(session+"/"+condition, func(t *testing.T) {
				feed := newTestAttentionFeed(t)
				project, other := t.TempDir(), t.TempDir()
				for _, target := range []struct{ project, recipient string }{{other, "BlueLake"}, {project, "RedHill"}} {
					feed.PublishMailPending(target.project, "sender", target.recipient, "unrelated unread", 1, "")
					feed.PublishMailAckRequired(target.project, "sender", target.recipient, "unrelated acknowledgement", 2, "")
				}
				// An exact session tag cannot substitute for project evidence.
				feed.Append(AttentionEvent{Session: session, Category: EventCategoryMail, Type: EventTypeMailReceived,
					Actionability: ActionabilityInteresting, Severity: SeverityInfo, Summary: "unscoped mail",
					Details: map[string]any{"to": "BlueLake"}})
				pending := feed.PublishMailPending(project, "sender", "BlueLake", "selected unread", 3, "")
				ack := feed.PublishMailAckRequired(project, "sender", "BlueLake", "selected acknowledgement", 4, "")
				want := pending.Cursor
				if condition == WaitConditionMailAckRequired || condition == WaitConditionActionRequired {
					want = ack.Cursor
				}
				out, code := captureAttentionReplayResponse(t, AttentionOptions{
					Feed: feed, Session: session, MailTo: " bluelake ", Condition: condition,
					Timeout: time.Second, PollInterval: time.Millisecond,
					ResolveProject: func() (string, error) { return project, nil },
				})
				if code != 0 || !out.Success || out.TriggerEvent == nil || out.TriggerEvent.Cursor != want ||
					out.Digest == nil || out.Digest.EventCount != 2 || out.CursorInfo.EndCursor != ack.Cursor {
					t.Fatalf("recipient wait leaked other inboxes or lost global cursor: code=%d output=%+v", code, out)
				}
			})
		}
	}
}
