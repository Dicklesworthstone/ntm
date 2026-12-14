# Attention Feed Contract

> **Authoritative specification for the ntm attention feed system.**
> This document defines the JSON semantics, event envelopes, cursor mechanics, and operator loop for AI agents consuming ntm's attention feed.

**Status:** IMPLEMENTED
**Bead:** br-aa0nj (initial), bd-j9jo3.9.4 (refresh)
**Created:** 2026-03-21
**Updated:** 2026-11-29

---

## 1. Foundational Principle

**The LLM is the driver; ntm is the nervous system.**

ntm provides:
- **Sensing:** observe agent states, session health, alerts, beads, mail
- **Actuation:** spawn, send, interrupt, wait, route

ntm does NOT provide:
- Planning, scheduling, or mission runtime
- A second source of truth for task/coordination state
- Opaque heuristics that cannot be explained in code/tests

The attention feed is a **read-only event stream** that tells the operator "what changed" so they can decide what to do next. All actions flow through existing robot commands.

---

## 2. The Operator Loop

The canonical operator loop is:

```
1. BOOTSTRAP:  snapshot → establish baseline state, get initial cursor
2. POLL:       events?cursor=X → get new events since cursor
3. TRIAGE:     digest/attention → get prioritized what-changed summary
4. ACT:        robot-send, robot-interrupt, etc. → take action
5. WAIT:       wait?condition=X → block until condition met
6. REPEAT:     goto POLL
```

### 2.1 Cold Start

On first invocation or after context loss, an operator MUST call `--robot-snapshot` to establish baseline state. This returns:
- Full system state (sessions, agents, beads, alerts, mail)
- An initial cursor for subsequent `--robot-events` calls
- Profile/defaults in effect

### 2.2 Cursor Expiration and Resync

If a cursor expires (events have been garbage-collected), the events command returns:

```json
{
  "success": false,
  "error_code": "CURSOR_EXPIRED",
  "error": "Cursor 18 has expired. Events before cursor 25 have been garbage-collected.",
  "requested_cursor": 18,
  "earliest_cursor": 25,
  "hint": "Call --robot-snapshot to resync full state and obtain a fresh cursor.",
  "resync_required": true
}
```

The operator MUST call `--robot-snapshot` to resync and obtain a fresh cursor.

### 2.3 Durable source observations

Projection refreshes publish changes to source state. They do not renew an
unchanged item merely because a CLI process starts, a cooldown expires, or old
journal rows are collected. Each project and source has a durable observation
baseline; a changed material value and its new baseline commit in one SQLite
transaction. Concurrent collectors serialize publication, and an older
collection cannot overwrite a newer baseline. An unavailable or incomplete
source preserves its last valid baseline.

The tracker observer reads the complete verified canonical Beads JSONL export,
including custom statuses, closed beads, and comments. The first valid export
establishes a quiet baseline. Later observed status changes, closes, and new
comment identities produce `bead.updated`, `bead.closed`, and
`bead.comment_added`, all with at least `interesting` actionability. These
events do not depend on dispatch through `ntm assign`. A change of tracker
source path establishes a new baseline rather than replaying its history.

The resident monitor checks tracker changes and canonical live pane
observations in its existing 10-second loop, independently of optional
coordinator actions. A transition to confidently idle produces `agent.idle` at
`interesting` actionability. This includes a turn that stops mid-task at an idle
prompt; it does not assert task completion. An agent waiting on its own
background job is not idle. First samples, stale or failed observations, and
replacement pane/process identities cannot fabricate an idle transition.

If an idle-event write fails, the running monitor retains the original batch
and retries it before collecting another attention sample. The event keeps its
observed timestamp and pane/process identity even if the agent resumes work,
capture fails, or the pane disappears. Attention intake pauses until that batch
drains, bounding pending events to one session scan; timeline and recovery
observations continue. Pending events are held in memory until committed, so
only committed events survive a monitor process restart. Pending events retain
the feed's existing retention window.

Tracker deltas describe successive valid observations. Intermediate statuses
that change entirely between polling ticks are not reconstructed. Assignment
webhooks remain a separate source of explicit bead outcome facts and can
coexist with tracker observations of the same outcome; there is no exactly-once
guarantee across these sources. Assignment webhooks do not synthesize agent
completion or idle events.

#### Durable write recovery

A feed attached to SQLite assigns a replay cursor only after the store commits
an event. A transient write failure never switches that feed to locally
allocated cursors. Event-bus, actuation, context-pressure, and process-triage
publishers retain failed writes in an ordered retry buffer. An accepted pending
event has cursor `0`; it is absent from replay and subscriber delivery until it
commits. Retries run independently of heartbeats and subscribers, preserving the
original timestamp, payload, and cooldown operation.

The buffer defaults to at most 10,000 events and 16 MiB of serialized event
data. At capacity, new writes are rejected and the rejection is logged and
counted; already accepted events are never evicted to make space. Feed
statistics expose pending writes, pending bytes, rejected writes, the latest
persistence error, and degraded persistence. A recovered writer drains the
accepted prefix in order. Transactional cooldown checks run again on retry, so
an event already published by another process can suppress the pending copy.

Strict producers (`AppendDurable` and atomic source observations) retain their
own retry responsibility. They receive an error while earlier accepted writes
remain pending; the feed does not also enqueue their failed attempts. This
keeps retries from duplicating events or overtaking the buffered prefix.

Shutdown closes write intake, attempts a final drain, and joins the writer
before the owning state store closes. Its final-drain budget is checked between
writes; an in-flight store operation must finish before shutdown returns.
Uncommitted buffer contents remain in memory, so a process crash or a storage
outage lasting through shutdown can still lose them. The retry buffer is not a
durable outbox and does not extend event retention.

#### Authoritative replay and cursor handoff

Incremental replay, recent-tail queries, digests, and attention polling use
SQLite whenever the feed has a configured store. If the replay window or event
page cannot be read, the query returns an error. The process's resident journal
cannot substitute for rows committed by other processes. Incremental pages use
one SQLite snapshot for the replay window and its rows. A feed with conflicting
legacy journal-only cursors fails closed instead of merging those cursors into
durable history.

Resume cursors come from the page actually inspected or the authoritative
boundary captured by a start-now read. Replay-window metadata may describe a
newer head, but it cannot advance a response's continuation. In particular, an
empty first page retains cursor `0` even if another process commits an event
before the response reads its display statistics.

`--robot-attention` and attention-based `--robot-wait` report durable-read
failures as errors rather than successful wakes or ordinary timeouts. Once a
wait has established its starting boundary, a read failure preserves that
boundary for retry, including any earlier evidence needed by a composed wait.
An omitted wait cursor or explicit start-now cursor `-1` must be resolved by
an authoritative read; the resolved boundary is reused for polling, the final
digest, and retry instructions.

An expired cursor still requires the documented snapshot resynchronization.
The earliest retained cursor is metadata, not an event the caller has consumed,
so an expiry error must not offer it as an advanced continuation.

### 2.4 Session and project scope

`--attention-session=S`, session-scoped event/digest queries, and corresponding
HTTP/SSE/WebSocket filters include events for exactly `S` plus project-wide
events whose `details.project_dir` matches that session's recorded canonical
project directory. Tracker and mail producers preserve project scope instead
of guessing a session or pane. Other sessions' events remain scoped to those
sessions even when they share a project.

An empty `session` field alone does not establish project membership.
Unattributed global events and events from another project remain excluded from
a session query; unknown session membership is exact-session-only. Unfiltered
queries continue to include all projects. Long-lived stream subscriptions use
the project membership resolved when the subscription starts.

---

### 2.5 Recipient-specific mail waits

`--attention-mail-to=<agent>` selects one existing Agent Mail recipient for
`--robot-attention` or an attention-based `--robot-wait`. The CLI polls that
inbox directly within the wait's deadline, so a standalone supervisor can
receive mail without a resident monitor or a managed worker registration.

```bash
# From the supervisor's project, wait for new unread mail.
ntm --robot-attention --attention-mail-to=BlueLake \
  --attention-condition=mail_pending --attention-cursor=-1

# Combine a session's live pane condition with mail to one recipient.
ntm --robot-wait=myproject --wait-until=idle,mail_pending \
  --attention-mail-to=BlueLake --attention-cursor=42
```

A named session supplies its verified live project; standalone attention uses
the current project. Recipient matching is case-insensitive and project-scoped.
Both the wake event and returned digest apply this selector, and the next
attention command retains it. Other event categories keep their session and
profile filters. Startup skips the broad project inbox sweep for these waits.

Inbox polling reads bounded headers without marking messages read, sending
acknowledgements, or registering identities. A start-from-now cursor (`-1`, or
an omitted cursor for `--robot-wait`) first publishes existing unread mail and
then establishes its baseline. An explicit cursor, including `0`, replays from
that cursor and observes newly fetched mail without rebasing. Inbox or durable
publication failures preserve the undelivered starting cursor for retry.

## 3. Event Envelope

All events share a normalized envelope:

```json
{
  "cursor": 42,
  "ts": "2026-03-21T02:30:45.123456Z",
  "session": "myproject",
  "pane": 2,
  "category": "agent",
  "type": "state_change",
  "source": "activity_detector",
  "actionability": "interesting",
  "severity": "info",
  "summary": "Agent cc_2 transitioned from busy to idle",
  "details": {
    "agent_type": "claude",
    "previous_state": "busy",
    "current_state": "idle",
    "duration_sec": 342
  },
  "next_actions": [
    {
      "label": "Check output",
      "command": "ntm --robot-tail=myproject --panes=2 --lines=100"
    },
    {
      "label": "Send next task",
      "command": "ntm --robot-send=myproject --panes=2 --msg=\"...\""
    }
  ]
}
```

### 3.1 Field Definitions

| Field | Type | Required | Description |
|-------|------|----------|-------------|
| `cursor` | int64 | Yes | Monotonically increasing integer sequence cursor for replay (`> 0`). |
| `ts` | string | Yes | RFC3339Nano timestamp when event occurred |
| `session` | string | No | Session name if event is session-scoped. Absent for global events. |
| `pane` | integer | No | Pane index when known. The tmux physical `%ID` is never interpreted as an index. `details.pane_ref` preserves a full pane reference and `details.pane_index` explicitly represents index zero. |
| `category` | string | Yes | Event category. See §3.2 |
| `type` | string | Yes | Event type within category. See §3.2 |
| `source` | string | Yes | Component that generated event (e.g., `activity_detector`, `health_monitor`, `bead_tracker`) |
| `actionability` | string | Yes | See §4 |
| `severity` | string | Yes | `debug`, `info`, `warning`, `error`, `critical` |
| `summary` | string | Yes | Human-readable one-line summary |
| `details` | object | No | Event-specific structured data. Schema varies by type. |
| `next_actions` | array | No | Mechanical follow-up commands. See §5. |

### 3.2 Event Categories and Types

**Category: `agent`**
| Type | Description |
|------|-------------|
| `state_change` | Agent transitioned between idle/busy/error/compacting |
| `idle` | Canonical live observation became confidently idle; available for operator inspection |
| `output_detected` | New output appeared in agent pane |
| `error_detected` | Error pattern detected in output |
| `compaction_started` | Agent began context compaction |
| `compaction_completed` | Agent finished context compaction |
| `crash_detected` | Agent process appears to have crashed |
| `restart_required` | Agent needs restart (e.g., rate limit hit) |

**Category: `session`**
| Type | Description |
|------|-------------|
| `created` | New session spawned |
| `attached` | Session attached |
| `detached` | Session detached |
| `killed` | Session terminated |
| `agent_added` | New agent pane added |
| `agent_removed` | Agent pane removed |

**Category: `bead`**
| Type | Description |
|------|-------------|
| `ready` | Bead became ready (blockers cleared) |
| `claimed` | Bead claimed by an agent |
| `closed` | Bead closed |
| `updated` | Observed tracker status change, including custom statuses |
| `comment_added` | New tracker comment identity observed |
| `blocked` | Bead became blocked |
| `priority_changed` | Bead priority changed |

**Category: `mail`**
| Type | Description |
|------|-------------|
| `received` | New mail received |
| `ack_requested` | Message requires acknowledgment |
| `thread_updated` | Thread received new message |

**Category: `alert`**
| Type | Description |
|------|-------------|
| `raised` | New alert raised |
| `cleared` | Alert condition cleared |
| `escalated` | Alert escalated in severity |

**Category: `conflict`**
| Type | Description |
|------|-------------|
| `file_conflict` | Multiple agents editing same file |
| `reservation_conflict` | File reservation conflict |

**Category: `health`**
| Type | Description |
|------|-------------|
| `degraded` | System health degraded |
| `recovered` | System health recovered |
| `quota_warning` | API quota approaching limit |
| `quota_exceeded` | API quota exceeded |

**Category: `system`**
| Type | Description |
|------|-------------|
| `heartbeat` | Periodic liveness signal (see §10) |
| `cursor_expiry_warning` | Cursor approaching expiration |

---

## 4. Actionability Classes

Events are classified by how urgently they demand operator attention:

| Class | Meaning | Examples |
|-------|---------|----------|
| `background` | Informational, no action typically needed | Session attached, heartbeat |
| `interesting` | Worth noticing but not urgent | Agent became idle, tracker status changed, bead closed, comment added, mail received |
| `action_required` | Demands prompt operator decision | Error detected, quota exceeded, conflict, crash |

**Important:** Actionability is NOT the same as severity. A `warning` severity event might be `background` (e.g., quota at 80%), while an `info` severity event might be `action_required` (e.g., explicit approval request).

---

## 5. Next Actions

The `next_actions` array provides mechanical follow-up commands. These are NOT suggestions or heuristics—they are concrete robot commands that make sense as immediate responses.

### 5.1 Rules

1. **Must be executable:** Each action must be a valid ntm robot command.
2. **Must be self-contained:** No placeholders or `...` that require operator inference.
3. **Must point to real surfaces:** Only reference commands that exist in `--robot-capabilities`.
4. **Must be mechanically derivable:** If the action requires judgment, omit it.
5. **No hypothetical commands:** Never suggest commands that might exist in the future.

### 5.2 Structure

```json
{
  "next_actions": [
    {
      "label": "Check agent output",
      "command": "ntm --robot-tail=myproject --panes=2 --lines=50",
      "rationale": "Agent just finished work"
    },
    {
      "label": "Diagnose error",
      "command": "ntm --robot-diagnose=myproject --diagnose-pane=2",
      "rationale": "Error pattern detected"
    }
  ]
}
```

| Field | Type | Required | Description |
|-------|------|----------|-------------|
| `label` | string | Yes | Short human-readable action name |
| `command` | string | Yes | Complete ntm command to execute |
| `rationale` | string | No | Brief explanation why this action is relevant |

---

## 6. Cursor Semantics

### 6.1 Format

Cursors are monotonically increasing signed 64-bit integers (`int64`, e.g., `42`) assigned by the durable attention journal (`internal/robot/attention_contract.go`).

Example: `42`

### 6.2 Properties

1. **Monotonically increasing:** cursor A < cursor B iff event A was committed before event B
2. **Globally ordered:** Cursors are ordered across all event sources
3. **Replay-safe:** Requesting events with `--since-cursor=X` returns all events with `cursor > X`
4. **Idempotent:** Same cursor always returns same events (modulo garbage collection)

### 6.3 Retention and Expiration

- Events are retained for at least **1 hour** after generation
- Retention may be extended based on system load and storage
- When a cursor expires, `CURSOR_EXPIRED` error is returned (see §2.2)

### 6.4 Cursor in Snapshot

`--robot-snapshot` always returns integer cursor bounds (`latest_cursor` / `cursor`) representing the current event position:

```json
{
  "success": true,
  "cursor": 42,
  "ts": "2026-03-21T02:30:45Z",
  "sessions": [...]
}
```

---

## 7. Command Cluster

### 7.1 `--robot-snapshot`

Full state dump with cursor for subsequent event polling.

```bash
ntm --robot-snapshot
ntm --robot-snapshot --since=2026-03-21T00:00:00Z  # Delta since timestamp
```

**Response:**
```json
{
  "success": true,
  "timestamp": "2026-03-21T02:30:45Z",
  "cursor": 42,
  "ts": "2026-03-21T02:30:45Z",
  "sessions": [...],
  "beads_summary": {...},
  "agent_mail": {...},
  "alerts": [...],
  "alerts_detailed": [...],
  "profile": {
    "name": "default",
    "description": "Standard monitoring profile"
  },
  "_agent_hints": {...}
}
```

### 7.2 `--robot-events`

Incremental event stream since cursor.

```bash
ntm --robot-events --since-cursor=42
ntm --robot-events --since-cursor=42 --events-limit=100
ntm --robot-events --since-cursor=42 --events-category=agent
ntm --robot-events --since-cursor=42 --events-actionability=action_required
```

**Response:**
```json
{
  "success": true,
  "timestamp": "2026-03-21T02:31:00Z",
  "cursor": 54,
  "events": [
    { /* event envelope */ },
    { /* event envelope */ }
  ],
  "has_more": false,
  "retention_expires_at": "2026-03-21T03:30:45Z"
}
```

**Parameters:**
| Flag | Type | Default | Description |
|------|------|---------|-------------|
| `--since-cursor` | int | 0 (beginning) | Cursor from previous snapshot/events call |
| `--events-limit` | int | 100 | Max events to return |
| `--events-category` | string | all | Event category filter |
| `--events-actionability` | string | all | Filter: `background`, `interesting`, `action_required` |
| `--events-session` | string | all | Filter to specific session |

### 7.3 `--robot-digest`

Token-efficient summary of what changed since cursor.

```bash
ntm --robot-digest
ntm --robot-digest --profile=minimal
```

**Response:**
```json
{
  "success": true,
  "timestamp": "2026-03-21T02:31:00Z",
  "cursor": 54,
  "digest": {
    "period_start": "2026-03-21T02:30:45Z",
    "period_end": "2026-03-21T02:31:00Z",
    "event_count": 12,
    "by_category": {
      "agent": 5,
      "bead": 3,
      "alert": 2,
      "health": 2
    },
    "by_actionability": {
      "background": 8,
      "interesting": 3,
      "action_required": 1
    },
    "highlights": [
      "Agent cc_2 became idle; inspect its output before assigning more work",
      "Bead br-xyz became ready",
      "Alert: quota at 85%"
    ],
    "action_required_summary": [
      {
        "event_type": "alert.raised",
        "summary": "API quota at 85% - consider throttling",
        "command": "ntm --robot-diagnose=myproject"
      }
    ]
  }
}
```

### 7.4 `--robot-wait`

Block until a named condition is met.

```bash
ntm --robot-wait=myproject --condition=idle --timeout=5m
ntm --robot-wait=myproject --condition=any_output --timeout=2m
ntm --robot-wait=myproject --condition=action_required --timeout=10m
```

**Named Conditions (exhaustive list):**

| Condition | Description |
|-----------|-------------|
| `idle` | All agents in session are idle |
| `any_idle` | At least one agent is idle |
| `busy` | At least one agent is busy |
| `all_busy` | All agents are busy |
| `any_output` | Any agent produced new output |
| `any_error` | Any agent encountered an error |
| `action_required` | Any action_required event occurred |
| `bead_ready` | Any bead became ready |
| `mail_received` | Any mail was received |

**No free-form condition DSL.** Conditions are enumerated and documented. This prevents:
- Ambiguity in condition parsing
- Version skew between client expectations and server capabilities
- Untestable condition combinations

**Response:**
```json
{
  "success": true,
  "timestamp": "2026-03-21T02:35:00Z",
  "condition": "idle",
  "met": true,
  "waited_ms": 45230,
  "cursor": 55,
  "triggering_event": {
    "cursor": 55,
    "type": "agent.state_change",
    "summary": "Agent cc_2 became idle"
  }
}
```

### 7.5 `--robot-attention`

Get prioritized items that currently need attention.

```bash
ntm --robot-attention
ntm --robot-attention --limit=5
ntm --robot-attention --attention-session=myproject
```

**Response:**
```json
{
  "success": true,
  "timestamp": "2026-03-21T02:31:00Z",
  "items": [
    {
      "rank": 1,
      "category": "alert",
      "type": "quota_warning",
      "summary": "API quota at 85%",
      "severity": "warning",
      "age_sec": 120,
      "next_actions": [...]
    },
    {
      "rank": 2,
      "category": "bead",
      "type": "ready",
      "summary": "Bead br-xyz ready: Implement auth flow",
      "severity": "info",
      "age_sec": 45,
      "next_actions": [...]
    }
  ],
  "total_action_required": 3,
  "_agent_hints": {
    "summary": "1 alert, 2 ready beads need attention"
  }
}
```

---

## 8. Transport Parity

All attention feed commands MUST produce identical JSON schemas across:
- **CLI:** stdout JSON (primary interface)
- **HTTP:** REST API response body
- **SSE:** Server-Sent Events stream (each event = one SSE message)
- **WebSocket:** JSON messages over WebSocket

### 8.1 SSE Format

```
event: attention
data: {"cursor":56,"type":"agent.state_change",...}
id: 56

event: attention
data: {"cursor":57,"type":"bead.ready",...}
id: 57

event: heartbeat
data: {"cursor_position":57,...}
id: 57
```

A reconnecting EventSource sends the last complete frame ID in the
`Last-Event-ID` header. It takes precedence over the original
`since_cursor` query parameter, including `-1`. IDs are decimal int64
cursors. The connection frame carries the requested starting position, or
the captured boundary for a new live-only subscription. Heartbeats carry the
last processed cursor, including rows excluded by the subscription filters.
An expired reconnect cursor receives the usual resynchronization error.

### 8.2 WebSocket Format

```json
{"type":"event","payload":{"cursor":56,"type":"agent.state_change",...}}
{"type":"event","payload":{"cursor":57,"type":"bead.ready",...}}
{"type":"heartbeat","payload":{"cursor":57,"ts":"2026-03-21T02:31:00Z"}}
```

### 8.3 Ordered replay and continuous delivery

Attention streams capture a fixed replay boundary when the subscription starts.
Requested history through that boundary is processed before later events. A
`since_cursor=-1` subscription starts after the captured boundary. Store-backed
streams read both replay and live events from the durable journal in cursor
order, including events committed by another process. Local publication
callbacks only wake the reader; they are not a separate delivery source. The
reader also polls independently of transport heartbeats, including when SSE
uses `heartbeat=0`.

The reader advances through each raw page, including rows excluded by the
subscription's filters. A reported `newest_cursor` describes the journal head;
it does not prove that the client received every event through that position.
Resume from the last received attention cursor rather than skipping to a newer
journal head.

The live reader's queue is bounded. When it fills, the reader waits without
blocking event producers or silently discarding unread events. WebSocket's
outbound queue is also bounded: overflow stops attention delivery, drains the
accepted prefix, and closes the connection so the client can reconnect from
its last received cursor. A slow reader that falls behind retained history
receives `CURSOR_EXPIRED` and must resynchronize with `ntm --robot-snapshot`.

After setup, a transient durable-read failure retries from the same reader
cursor. It does not substitute a partial local journal or advance past unread
rows. If the feed loses durable cursor continuity, the stream reports
`ATTENTION_DURABILITY_LOST` and stops; obtain a fresh snapshot and re-establish
the subscription after durable service is restored. Cursor expiry and
disclosure/redaction failures likewise stop the affected subscription before a
later event can conceal the missing position.

---

## 9. Profiles and Defaults

### 9.1 Profile Semantics

A **profile** is a named preset of filter/verbosity settings:

```json
{
  "profiles": {
    "default": {
      "description": "Standard monitoring",
      "categories": ["agent", "bead", "alert", "mail", "conflict", "health"],
      "min_actionability": "background",
      "min_severity": "info"
    },
    "quiet": {
      "description": "Action-required events only",
      "categories": ["agent", "alert", "conflict"],
      "min_actionability": "action_required",
      "min_severity": "warning"
    },
    "verbose": {
      "description": "All events including debug",
      "categories": ["*"],
      "min_actionability": "background",
      "min_severity": "debug"
    }
  }
}
```

### 9.2 Profile Selection

The shipped profile names are `operator`, `debug`, `minimal`, and `alerts`
(the `quiet`/`verbose` names above are this contract's design vocabulary).

```bash
ntm --robot-events --profile=alerts --since-cursor=42
```

### 9.3 Explicit Filters Override Profile

When explicit filters are provided alongside a profile, explicit filters win:

```bash
# Uses alerts profile but narrows to the bead category
ntm --robot-events --profile=alerts --events-category=bead --since-cursor=42
```

Response includes `filters_applied`:

```json
{
  "success": true,
  "filters_applied": {
    "profile": "quiet",
    "overrides": {
      "category": ["agent", "alert", "conflict", "bead"]
    }
  },
  "events": [...]
}
```

### 9.4 No Profile Specified

When no profile is specified, `default` is used:

```json
{
  "filters_applied": {
    "profile": "default",
    "overrides": null
  }
}
```

---

## 10. Transport Liveness and Schema Version

### 10.1 Heartbeat

For long-lived connections (SSE, WebSocket), a heartbeat event is sent every **30 seconds**:

```json
{
  "cursor": 58,
  "ts": "2026-03-21T02:31:00Z",
  "category": "system",
  "type": "heartbeat",
  "source": "event_stream",
  "actionability": "background",
  "severity": "debug",
  "summary": "Connection alive"
}
```

Heartbeat settings control liveness frames only; disabling them does not stop
attention-event polling or delivery.

**Client responsibility:** When heartbeats are enabled, if none is received for
60 seconds, consider the connection dead and reconnect.

### 10.2 Schema Version

All responses include schema version in the envelope:

```json
{
  "success": true,
  "schema_version": "1.0.0",
  "timestamp": "2026-03-21T02:31:00Z",
  ...
}
```

Schema version follows semver:
- **Major:** Breaking changes to field semantics
- **Minor:** New fields added
- **Patch:** Documentation/bug fixes only

### 10.3 Capability Discovery

`--robot-capabilities` includes attention feed commands and their parameters:

```json
{
  "commands": [
    {
      "name": "events",
      "flag": "--robot-events",
      "category": "attention",
      "description": "Get events since cursor",
      "parameters": [
        {"name": "since-cursor", "type": "int64", "default": 0},
        {"name": "events-limit", "type": "int", "default": 100},
        {"name": "events-category", "type": "string", "default": "all"},
        {"name": "profile", "type": "string", "default": "default"}
      ]
    },
    ...
  ],
  "attention_feed": {
    "schema_version": "1.0.0",
    "categories": ["agent", "session", "bead", "mail", "alert", "conflict", "health", "system"],
    "actionability_classes": ["background", "interesting", "action_required"],
    "severity_levels": ["debug", "info", "warning", "error", "critical"],
    "profiles": ["default", "quiet", "verbose"],
    "wait_conditions": ["idle", "any_idle", "busy", "all_busy", "any_output", "any_error", "action_required", "bead_ready", "mail_received"],
    "heartbeat_interval_sec": 30,
    "cursor_retention_min_sec": 3600
  }
}
```

---

## 11. Degraded State Handling

### 11.1 Component Health

Snapshot and digest outputs include component health markers:

```json
{
  "success": true,
  "component_health": {
    "activity_detector": {"status": "healthy"},
    "bead_tracker": {"status": "healthy"},
    "mail_checker": {"status": "degraded", "reason": "Agent Mail server unreachable", "since": "2026-03-21T02:00:00Z"},
    "alert_manager": {"status": "healthy"}
  },
  "degraded_components": ["mail_checker"],
  "sessions": [...]
}
```

### 11.2 Degraded Summary Markers

When a component is degraded, affected fields include a marker:

```json
{
  "agent_mail": {
    "_degraded": true,
    "_degraded_reason": "Agent Mail server unreachable",
    "_degraded_since": "2026-03-21T02:00:00Z",
    "unread": null,
    "threads": null
  }
}
```

### 11.3 Capabilities with Degraded State

`--robot-capabilities` reports current degradation:

```json
{
  "attention_feed": {
    "degraded_features": [
      {
        "feature": "mail_events",
        "reason": "Agent Mail server unreachable",
        "impact": "mail.* events will not be generated"
      }
    ]
  }
}
```

---

## 12. Help and Documentation

### 12.1 `--robot-help` Operator Loop

`--robot-help` includes the canonical operator loop:

```
ATTENTION FEED — Operator Loop
==============================

1. BOOTSTRAP:  ntm --robot-snapshot
   → Get full state, receive initial cursor

2. POLL:       ntm --robot-events --cursor=<cursor>
   → Get new events since cursor

3. TRIAGE:     ntm --robot-digest --cursor=<cursor>
   → Get prioritized what-changed summary

4. ACT:        Use suggested commands from next_actions
   → e.g., ntm --robot-send=... or ntm --robot-diagnose=...

5. WAIT:       ntm --robot-wait=SESSION --condition=idle
   → Block until condition met

If CURSOR_EXPIRED:
   → Call --robot-snapshot to resync

Wait conditions: idle, any_idle, busy, all_busy, any_output, any_error,
                 action_required, bead_ready, mail_received
```

### 12.2 Error Examples

**CURSOR_EXPIRED:**
```json
{
  "success": false,
  "error_code": "CURSOR_EXPIRED",
  "error": "Cursor 'evt_20260320120000000000000' has expired",
  "hint": "Call --robot-snapshot to resync and obtain fresh cursor",
  "resync_required": true
}
```

**INVALID_CURSOR:**
```json
{
  "success": false,
  "error_code": "INVALID_CURSOR",
  "error": "Cursor 'foo' is malformed",
  "hint": "Cursor must be in format evt_<timestamp_nanos>"
}
```

**UNKNOWN_CONDITION:**
```json
{
  "success": false,
  "error_code": "INVALID_INPUT",
  "error": "Unknown wait condition 'foo'",
  "hint": "Valid conditions: idle, any_idle, busy, all_busy, any_output, any_error, action_required, bead_ready, mail_received"
}
```

---

## 13. Golden Fixtures for Testing

The following scenarios MUST have golden fixtures in the test suite:

### 13.1 Success Scenarios

1. **Snapshot bootstrap:** Fresh snapshot with cursor, sessions, beads, alerts
2. **Event replay:** Events returned for valid cursor, new cursor returned
3. **Digest generation:** Summarized what-changed with highlights
4. **Wait condition met:** Successful wait with triggering event
5. **Attention list:** Prioritized action-required items

### 13.2 Error Scenarios

1. **CURSOR_EXPIRED:** Cursor too old, resync required
2. **INVALID_CURSOR:** Malformed cursor string
3. **UNKNOWN_CONDITION:** Invalid wait condition name
4. **TIMEOUT:** Wait timed out without condition met

### 13.3 Profile Scenarios

1. **Default profile:** No profile specified, default applied
2. **Explicit profile:** quiet/verbose profile selected
3. **Override profile:** Profile with explicit filter override
4. **Conflicting filters:** Profile + contradictory explicit filters

### 13.4 Degraded Scenarios

1. **Single component degraded:** mail_checker down, other healthy
2. **Multiple components degraded:** Partial observability
3. **Full degradation:** All components unhealthy

### 13.5 Transport Scenarios

1. **Heartbeat:** SSE/WebSocket heartbeat after 30s
2. **Reconnect:** Client reconnects after heartbeat timeout
3. **Schema version:** Version included in all responses

---

## 14. Exit Codes

Following robot API conventions:

| Code | Meaning |
|------|---------|
| 0 | Success |
| 1 | Error (invalid input, command failed) |
| 2 | Unavailable (feature not implemented, dependency missing) |

**Mapping:**
- `CURSOR_EXPIRED` → exit 1 (recoverable error)
- `INVALID_CURSOR` → exit 1
- `INVALID_INPUT` → exit 1
- `TIMEOUT` → exit 1
- `NOT_IMPLEMENTED` → exit 2

---

## 15. Implementation Notes for Future Beads

### 15.1 Event Generation

Events should be generated at the source (activity detector, health monitor, etc.) and published to a central event bus. The event bus:
- Assigns monotonic cursors
- Manages retention
- Handles subscriber delivery

### 15.2 Cursor Storage

Cursors are timestamp-based for simplicity. Consider:
- Nanosecond precision for ordering
- UTC timezone always
- No external sequence generator dependency

### 15.3 Testing Requirements

- **Unit tests:** Envelope validation, cursor comparison, profile merging
- **Integration tests:** Event generation from real components
- **E2E tests:** Full operator loop with real sessions
- **Golden fixtures:** Canonical examples for all scenarios in §13

### 15.4 Logging

Log contract mismatches when commands cannot satisfy guarantees:
- Missing cursor in snapshot (should never happen)
- Event ordering violation (cursor A > B but ts(A) > ts(B))
- Profile not found
- Unknown category/type (forward compatibility)

---

## Appendix A: Example Event Payloads

### A.1 Agent State Change

```json
{
  "cursor": 59,
  "ts": "2026-03-21T02:30:45.123456789Z",
  "session": "myproject",
  "pane": "0.2",
  "category": "agent",
  "type": "state_change",
  "source": "activity_detector",
  "actionability": "interesting",
  "severity": "info",
  "summary": "Agent cc_2 became idle after 5m42s",
  "details": {
    "agent_type": "claude",
    "previous_state": "busy",
    "current_state": "idle",
    "duration_sec": 342,
    "model": "claude-sonnet-4-6"
  },
  "next_actions": [
    {
      "label": "Check output",
      "command": "ntm --robot-tail=myproject --panes=2 --lines=100"
    }
  ]
}
```

### A.2 Bead Ready

```json
{
  "cursor": 60,
  "ts": "2026-03-21T02:31:00.987654321Z",
  "category": "bead",
  "type": "ready",
  "source": "bead_tracker",
  "actionability": "interesting",
  "severity": "info",
  "summary": "Bead br-xyz ready: Implement OAuth flow",
  "details": {
    "bead_id": "br-xyz",
    "title": "Implement OAuth flow",
    "priority": 1,
    "type": "task",
    "unblocked_by": ["br-abc", "br-def"]
  },
  "next_actions": [
    {
      "label": "View bead",
      "command": "br show br-xyz"
    },
    {
      "label": "Claim bead",
      "command": "br update br-xyz --status=in_progress"
    }
  ]
}
```

### A.3 Alert Raised

```json
{
  "cursor": 61,
  "ts": "2026-03-21T02:32:00.123456789Z",
  "session": "myproject",
  "pane": "0.3",
  "category": "alert",
  "type": "raised",
  "source": "health_monitor",
  "actionability": "action_required",
  "severity": "warning",
  "summary": "Agent cc_3: API quota at 85%",
  "details": {
    "alert_id": "alert_quota_001",
    "quota_type": "anthropic_api",
    "current_usage": 85,
    "threshold": 80,
    "reset_at": "2026-03-22T00:00:00Z"
  },
  "next_actions": [
    {
      "label": "Diagnose",
      "command": "ntm --robot-diagnose=myproject --diagnose-pane=3"
    },
    {
      "label": "Check tokens",
      "command": "ntm --robot-tokens --tokens-session=myproject"
    }
  ]
}
```

### A.4 Heartbeat

```json
{
  "cursor": 62,
  "ts": "2026-03-21T02:33:00Z",
  "category": "system",
  "type": "heartbeat",
  "source": "event_stream",
  "actionability": "background",
  "severity": "debug",
  "summary": "Connection alive"
}
```

---

## Appendix B: Changelog

- **2026-03-26:** Status updated to IMPLEMENTED; aligned with robot redesign (bd-j9jo3.9.4)
- **2026-03-21:** Initial contract (br-aa0nj)

---

*Reference: br-aa0nj, bd-j9jo3.9.4*
