# Robot Mode API Design Principles

> **Authoritative Reference** for NTM robot mode API design.
> All robot commands MUST follow these principles for consistency.

## Overview

NTM's robot mode provides a JSON API for AI agents and automation tools to interact with tmux sessions and agent orchestration. This document establishes the canonical patterns that ensure a coherent, intuitive, and ergonomic interface.

**Design Goals:**
1. **Predictable** - Consistent patterns across all commands
2. **Discoverable** - Self-documenting via `--robot-capabilities`
3. **Ergonomic** - Minimal typing, logical flag names
4. **Correct** - Do it right with no tech debt (no backwards compatibility guarantees in early development)

---

## 1. Command Naming Patterns

### 1.1 Core Session Operations

Session-scoped commands use `=SESSION` syntax:

```bash
--robot-send=SESSION        # Send prompts to agents
--robot-tail=SESSION        # Capture pane output
--robot-spawn=SESSION       # Create new session
--robot-context=SESSION     # Get context window usage
--robot-wait=SESSION        # Wait for agent states
--robot-interrupt=SESSION   # Send Ctrl+C to agents
--robot-activity=SESSION    # Get agent activity state
--robot-health=SESSION      # Get session health
--robot-diagnose=SESSION    # Comprehensive health check
```

### 1.2 Global Commands

Commands that operate globally (no session context) are bool flags:

```bash
--robot-status              # List all sessions
--robot-version             # Version info
--robot-plan                # bv global plan
--robot-tools               # Tool inventory
--robot-capabilities        # API discovery
--robot-snapshot            # Unified state dump
--robot-triage              # bv triage analysis
--robot-dashboard           # Dashboard summary
```

### 1.3 Tool Bridges

External tool integrations follow the `--robot-<tool>-<action>` pattern. Search
bridges take the query as the flag's value; shared modifiers stay unprefixed:

```bash
ntm --robot-cass-search="auth error" --since=7d --limit=20
ntm --robot-jfp-search="debugging"
ntm --robot-xf-search="rust async" --xf-limit=20
ntm --robot-dcg-check --command="rm -rf /data"
ntm --robot-mail-check --mail-project=myproj --mail-agent=cc_1

# AVOID: tool-prefixed copies of shared modifiers (deprecated aliases)
ntm --robot-cass-search="auth error" --cass-since=7d --cass-limit=20
```

### 1.3.1 Flywheel Tool Bridges (Inventory + Wrappers)

Use the tool inventory to discover what is available on the current machine:

```bash
ntm --robot-tools
```

Tool bridges are **optional**. When a tool is missing, robot commands return `DEPENDENCY_MISSING` with an actionable hint. Use `--robot-tools` and `--robot-capabilities` to confirm which wrappers are supported in your build.

**Implemented today**
- **JFP** (JeffreysPrompts): `--robot-jfp-status`, `--robot-jfp-list`, `--robot-jfp-search`, `--robot-jfp-show`, `--robot-jfp-suggest`, `--robot-jfp-export`, `--robot-jfp-update`, `--robot-jfp-categories`, `--robot-jfp-tags`, `--robot-jfp-bundles`
- **ACFS** (Flywheel setup/bootstrapping): `--robot-acfs-status` (alias: `--robot-setup`)
- **MS** (Meta Skill): `--robot-ms-search`, `--robot-ms-show`
- **DCG** (Destructive Command Guard): `--robot-dcg-status`
- **SLB** (two-person approvals): `--robot-slb-pending`, `--robot-slb-approve`, `--robot-slb-deny`
- **RU** (repo updater): `--robot-ru-sync` — shipped
- **GIIL** (image fetch): `--robot-giil-fetch` — shipped
- **XF** (archive search): `--robot-xf-search`, `--robot-xf-status` — shipped

**Planned / rolling out** (names follow `--robot-<tool>-<action>`; confirm via `--robot-capabilities`)
- **UBS** (Ultimate Bug Scanner): `--robot-ubs-*` (the human CLI already ships `ntm scan` / `ntm bugs`)

### 1.4 Resource Lookups

Simple ID/path lookups MAY use inline values:

```bash
--robot-bead-show=bd-123        # Single bead by ID
--robot-bead-claim=bd-123       # Claim bead by ID
--robot-forecast=bd-123         # Forecast for bead
--robot-impact=src/main.go      # Impact for file
--robot-schema=status           # Schema for type
```

---

## 2. Parameter Patterns

### 2.1 Global Shared Modifiers

These flags are shared across many commands and MUST NOT be tool-prefixed:

| Flag | Description | Used With |
|------|-------------|-----------|
| `--limit=N` | Max results to return | search, list commands |
| `--offset=N` | Pagination offset | list commands |
| `--since=DATE` | Start date filter | search, history, diff |
| `--until=DATE` | End date filter | search commands |
| `--panes=1,2,3` | Filter to specific panes | session commands |
| `--all` | Include user pane (default: agent panes only) | send, interrupt |
| `--lines=N` | Lines to capture | tail, inspect |
| `--query=Q` | Search query | search commands |
| `--type=T` | Filter by agent type | send, ack, interrupt, activity, wait, route, history |
| `--attention-session=S` | Filter attention by session | attention |
| `--timeout=D` | Operation timeout | wait, ack, interrupt |
| `--verbose` | Detailed output | status, health commands |
| `--dry-run` | Preview without executing | send, spawn, restart |
| `--output=PATH` | Output file path | save, monitor |

Note: `--robot-limit` and `--robot-offset` are accepted as explicit aliases for robot list outputs (status, snapshot, history). Unprefixed flags remain canonical.

**Example (Correct):**
```bash
ntm --robot-cass-search="auth" --limit=20 --since=7d
ntm --robot-alerts --alerts-type=error --session=myproject
ntm --robot-wait=myproject --timeout=2m --panes=1,2
```

**Example (Deprecated):**
```bash
ntm --robot-cass-search="auth" --cass-limit=20 --cass-since=7d  # Old pattern
ntm --robot-alerts --alerts-session=myproject                  # Old pattern
```

### 2.2 Tool-Specific Modifiers

Only use tool prefix for options unique to that tool:

| Flag | Description | Why Prefixed |
|------|-------------|--------------|
| `--spawn-cc=N` | Claude agents to spawn | spawn-specific |
| `--spawn-cod=N` | Codex agents to spawn | spawn-specific |
| `--spawn-agy=N` | Antigravity agents to spawn | spawn-specific |
| `--spawn-grok=N` | Grok Build agents to spawn | spawn-specific |
| `--spawn-omp=N[:model[:effort]]` | Oh My Pi (`omp`) agents to spawn; effort maps to `--thinking` | spawn-specific |
| `--spawn-oc=N[:model]` | OpenCode (`oc`) agents to spawn; model is `provider/model` | spawn-specific |
| `--spawn-gmi=N` | Gemini agents to spawn (legacy) | spawn-specific |
| `--spawn-preset=NAME` | Use preset recipe | spawn-specific |
| `--probe-method=M` | Probe detection method | probe-specific |
| `--xf-mode=semantic` | XF search mode | xf-specific |
| `--bulk-strategy=S` | Bulk assign strategy | bulk-assign-specific |

Grok Build phase 2 (GH#251) automates the authenticated fullscreen TUI: robot
send, retasking interrupt, restart, readiness waits (`--spawn-wait`), assignment
(`--spawn-assign-work`), and restore-time relaunch work on Grok panes. Personas
are refused because the Grok Build CLI has no system-prompt mechanism.

### 2.3 Aliases for Backward Compatibility

When standardizing flags, keep old prefixed versions as aliases:

```go
// Canonical (new)
rootCmd.Flags().IntVar(&limit, "limit", 20, "Max results to return")
// Alias (deprecated, kept for backward compatibility)
rootCmd.Flags().IntVar(&limit, "cass-limit", 20, "DEPRECATED: use --limit")
```

### 2.4 Assignment Score Relaxation

`ntm --robot-assign=SESSION --strategy=quality --relax` explicitly retries an
empty strict recommendation plan with half the strategy's minimum score.
`balanced`, `quality`, and `dependency` lower the default floor from `0.3` to
`0.15`; `speed` lowers its existing `0.15` floor to `0.075`. `simple` has no score
floor and is unchanged. The flag defaults to false, and a strict plan containing
any recommendation is returned unchanged even when relaxation is requested.

Scored strategies use context consumption from the same fresh observation that
establishes pane availability. Relaxation does not change that evidence, the
context limit, durable pane occupancy, requested bead filters, operator gates,
or dependency eligibility. Recommendations remain advisory; executing them uses
the ordinary claim, reservation, and fresh dispatch checks.

Each fallback recommendation carries `relaxation`; ordinary recommendations omit
it. The score is unchanged because only the acceptance threshold is lower:

```json
{
  "relaxation": {
    "relaxed_constraints": ["minimum_assignment_score"],
    "original_score": 0.225,
    "relaxed_score": 0.225,
    "original_threshold": 0.3,
    "relaxed_threshold": 0.15
  }
}
```

The human command `ntm assign SESSION --strategy=balanced --relax` exposes the
same opt-in policy through its allocation planner, using that planner's default
floor of `0.25` and fallback floor of `0.125`. Its assignment items carry the same
receipt and retain resource-pressure and assignment-capacity gates. Other human
assignment strategies have no score-floor fallback.

---

## 3. Output Envelope

All robot commands MUST include these fields:

```json
{
  "success": true,
  "timestamp": "2026-01-22T10:30:00Z",
  "error": null,
  "error_code": null,
  "hint": null
}
```

### 3.1 Success Response

```json
{
  "success": true,
  "timestamp": "2026-01-22T10:30:00Z",
  "sessions": [...],
  "_agent_hints": {
    "summary": "3 sessions active, 12 agents total"
  }
}
```

### 3.2 Error Response

```json
{
  "success": false,
  "timestamp": "2026-01-22T10:30:00Z",
  "error": "Session 'myproject' not found",
  "error_code": "SESSION_NOT_FOUND",
  "hint": "Use --robot-status to list available sessions"
}
```

### 3.3 Is-Working Classification Evidence

Each pane returned by `--robot-is-working=SESSION` includes
`indicator_basis`, the authoritative signal that drove its current verdict.
`indicators.work` remains the complete diagnostic list of matching patterns;
it is not itself a precedence explanation.

| `indicator_basis` | Meaning |
|---|---|
| `claude_live_spinner` | Claude's most-recent live spinner wins over its bottom-pinned prompt. |
| `claude_finished_turn_prompt` | A completed Claude turn and prompt outrank stale elapsed-time labels. |
| `codex_live_working_indicator` | A current Codex working/interrupt marker is present in the live window. |
| `codex_composer_placeholder` | Codex's `Ask Codex` composer is waiting for input, not working. |
| `background_job_footer` | The foreground turn is quiet and the pane still reports agent-owned background work. |
| `canonical_working_observation` / `canonical_idle_observation` | The fresh canonical pane observation safely corrected the parser verdict. |
| `rate_limit_indicator`, `error_indicator`, `parser_work_indicator`, `idle_prompt`, `insufficient_evidence` | The corresponding fallback or terminal signal determined the result. |

For Claude Code, Codex, and Antigravity, a live job count keeps
`is_working: true`, `is_idle: false`, and `safe_to_dispatch: false`.
`background_job_count` totals the jobs listed by the CLI. For example,
Claude's `1 shell, 2 monitors · ↓ to manage` reports three jobs.
`waiting_on_own_job: true` identifies a pane with jobs and no foreground
work indicator. For Claude Code with an empty, visible prompt and no queued
input, `recommendation: "WAITING_ON_JOB"` distinguishes that state from
a live turn. The `is_working` flag includes background work so automated
restarts stay blocked. A prompt containing a draft retains
`DO_NOT_INTERRUPT`. The activity classifier reports `WAITING_ON_JOB` for a quiet
turn with outstanding jobs. Idle and completion waits stay pending while
jobs run, and assignment skips the pane, including with `--watch` or
`--relax`. Once the job evidence clears, normal idle detection resumes.

### 3.4 Post-Action Verification Evidence

`success: true` means the requested API operation completed. It is not, by
itself, evidence that an agent consumed a prompt, a newly spawned CLI reached
a usable prompt, or a restart replaced the intended process. Mutating robot
callers MUST use the command-specific evidence below before treating an action
as complete.

| Operation | Evidence to inspect | Meaning and limitations |
|---|---|---|
| `--robot-send` | `targets`, `successful`, and `failed` | A successful target received the tmux delivery attempt. This is dispatch evidence only; it does not prove the agent processed the prompt. |
| `--robot-send` with `--verify-render` | One `render_evidence` entry per target; require `delivered_and_rendered: true` for every target | NTM captures bounded pane output before and after dispatch; a delivered pane whose screen still matches the baseline is re-captured for up to ~2s, because TUIs such as Claude Code redraw their composer shortly after a paste lands (this matters most for `--enter=false`). `delivered_and_rendered` requires dispatch success, both captures, and a changed rendered output. Missing, unchanged, or unavailable evidence makes the overall response `success: false`; it proves rendered delivery, not prompt comprehension. |
| `--robot-send` with `--track` | `send` plus `ack.confirmations`, `ack.pending`, `ack.failed`, and `ack.timed_out` | A confirmation reports new response evidence, its `ack_type`, time, and latency. Echoing the input alone is insufficient, including multiline or wrapped prompts. Failed baseline captures make verification and the overall operation fail even when dispatch succeeded. Failed, pending, or timed-out panes require follow-up; do not retry blindly. |
| `--robot-tail=SESSION --fresh` | Per-pane `capture_collected_at`, `capture_provenance`, and optional `capture_error` | A direct post-action observation. `capture_provenance: "live"` is fresh capture evidence; `"unavailable"` means the pane was not observed and is not evidence of no effect. |
| `--robot-spawn` with `--spawn-wait` | The command waits up to `--spawn-timeout` for ready observations | Readiness-gated spawn evidence. A timeout is an error rather than a claim that all agents booted; inspect the resulting session with a fresh tail. |
| `--robot-spawn` with `--spawn-prompt` | Per-agent `prompt_deliveries[]` (`prompt_sent`, `delivered_at`, `error`) and the `stagger.schedule[]` it was paced on | Dispatch evidence after the implied readiness wait, through the same idle-gated dispatch port as robot send. Any `prompt_sent: false` fails the envelope with `PROMPT_SEND_FAILED`; like `--robot-send` without `--track`, it does not prove the agent processed the prompt. |
| `--robot-spawn` with automatic handoff recovery | `recovery.delivered_to` plus `prompt_deliveries[]` or `assignments[]` | `recovery.injected_text` is prepared context only. Listed panes have a successful current prompt dispatch after readiness. Preview, readiness failure, and historical ledger replay cannot establish a new handoff delivery. REST failures retain partial evidence in top-level `details.spawn`; swarm jobs retain it in the job result. |
| `--robot-exit-cli` and `--robot-kill-agent` | Per-pane `pane_state` (`present`, `missing`, `unknown`), `process_state` (`running`, `exited`, `unknown`), `shell_pid`, `agent_pids`, `exited`, `shell_preserved`, `refused`, and `verification_failed` | Process and pane evidence are independent. `exited` refers to the original observed process tree, including when its pane disappeared; a missing or retained dead pane never counts as a preserved shell or overall success. `verification_failed` means an observation failed and can coexist with a confirmed process exit. `refused` means further mutation was withheld. Relaunch requires fresh evidence of the same idle shell. |
| Restart/respawn paths | `pane_shell_pids`, `process_alive`, and relaunch status | A respawn must show a changed `pane_shell_pids.after`; unchanged or absent PID evidence is not a verified restart. |

Pane-preserving lifecycle operations require local process evidence and a live,
persistent interactive shell at the pane root. Direct-exec agents and shells
running a one-shot command or script are refused before exit keys or signals.
An `exec agent` launch has replaced the shell and is also refused. In a batch,
all selected roots must pass this admission check before any pane is changed.

Exit keys are bound to the original pane, shell, and observed foreground process
lifetimes. A late second key or retry is withheld if the original agent exited,
the foreground job changed, or observation failed. Cancellation stops input and
signals; a bounded read-only reconciliation can still confirm that an earlier
key completed the exit. An already idle, verified shell is a successful no-op.
Do not infer that an unknown process is stuck or escalate on a failed query.
`--robot-kill-agent` can terminate observed stopped/background descendants and
their helpers, but never signals the root shell. Relaunch preserves the saved
launch specification and occurs only after a freshly verified idle-shell result.

#### Explicit environment recovery for a saved launch

NTM records the names of operator-supplied launch environment variables, but
deliberately omits their values from durable launch metadata. A dead agent may
therefore need explicit recovery input before it can be restarted in place.
Neither `ntm respawn` nor `--robot-restart-pane` substitutes the current shell's
environment for those missing values.

Supply `--restart-env-file=PATH` with exactly one explicit `--panes` selector.
The file must be a private, owner-readable regular file (mode `0600` or `0400`),
not a symlink. It contains one JSON object with string values and exactly the
environment names required by that pane's saved launch. For example, a pane
whose refusal lists the five names below can use:

```json
{
  "AGENT_MAIL_AGENT": "BlueLake",
  "BEADS_DIR": "/work/project/.beads",
  "BV_ROBOT_NOT_READY_LABELS": "not-ready",
  "PATH": "/usr/local/bin:/usr/bin:/bin",
  "ZAI_SEAT_ROLE": "reviewer"
}
```

Create the file privately before entering values with an editor or a trusted
credential provider. Do not put secret values in CLI arguments or shell history.
The input is JSON data, never sourced as a shell script. NTM rejects duplicate
names, non-string values, malformed or oversized input, and unsafe environment
controls. Empty strings are explicit values; an absent key is missing input.
An unscoped file cannot be applied to a batch of panes because their identities,
roles, and credentials may differ.

```bash
ntm respawn myproject --panes=%7 --restart-env-file=/private/recovery.json --dry-run
ntm respawn myproject --panes=%7 --restart-env-file=/private/recovery.json --force

ntm --robot-restart-pane=myproject --panes=%7 --restart-env-file=/private/recovery.json --dry-run
ntm --robot-restart-pane=myproject --panes=%7 --restart-env-file=/private/recovery.json
```

Both dry-run interfaces perform the same launch and environment preflight as
execution, without respawning the pane. A failed preflight reports failure and
leaves the pane untouched. Each invocation reads the file once; recovery values
are not added to saved launch metadata and must be supplied again for a future
restart. Keep or remove the operator-managed input file according to your own
credential policy. Existing model, reasoning effort, launcher profile, prompt
integrity, PID-change verification, and readiness checks still apply.

The durable attention feed mirrors actuation progress as `request`, `outcome`,
and `verification` events. For tracked sends, the verification event records
the target set, confirmations, failed and pending targets, timeout state, and one of
`confirmed`, `failed`, `partial_timeout`, `timed_out`, or `pending`. It is suitable for
asynchronous monitoring; command responses remain the primary evidence for the
specific invocation.

Example: dispatch a prompt and require bounded downstream evidence rather than
assuming that an accepted keypress was consumed.

```bash
ntm --robot-send=payments --msg='Run focused tests and report the result.' --track --timeout=30s
ntm --robot-send=payments --msg='Run focused tests and report the result.' --verify-render
ntm --robot-tail=payments --fresh --panes=1,2
```

An orchestrator should advance only for panes in `ack.confirmations` (or after
an independently fresh, live observation establishes the intended effect).
It should surface `pending`, `failed`, timed-out, or unavailable capture
results for remediation instead of reporting a verified outcome.

### 3.5 Standard Error Codes

| Code | Meaning |
|------|---------|
| `SESSION_NOT_FOUND` | Session does not exist |
| `SESSION_IDENTITY_CHANGED` | The name no longer resolves to the tmux session the operation is bound to (killed or renamed away, possibly replaced; server restarted; or NTM has no record of creating it). A session may exist under the name; nothing was done to it. REST 409 |
| `PANE_NOT_FOUND` | Pane does not exist |
| `TOOL_NOT_FOUND` | External tool not installed |
| `PROJECT_NOT_FOUND` | Project does not exist |
| `AGENT_NOT_FOUND` | Agent does not exist |
| `THREAD_NOT_FOUND` | Thread does not exist |
| `INVALID_FLAG` | Invalid flag combination |
| `INVALID_ARGS` | Required argument missing or empty (e.g. `--robot-send` without a usable `--msg`/`--msg-file`) |
| `INVALID_INPUT` | Invalid parameter value |
| `DEPENDENCY_MISSING` | Required external tool not installed or vanished mid-run |
| `MISSING_REQUIRED` | Required parameter missing |
| `TIMEOUT` | Operation timed out |
| `NOT_IMPLEMENTED` | Feature not yet available |
| `PERMISSION_DENIED` | Authorization required |
| `INTERNAL_ERROR` | Unexpected internal error |

---

## 4. Exit Codes

| Code | Meaning | When Used |
|------|---------|-----------|
| 0 | Success | Operation completed successfully |
| 1 | Error | Parse error, command failed, invalid input |
| 2 | Unavailable | Tool not installed, NOT_IMPLEMENTED |

**Exit Code Mapping:**
- `TOOL_NOT_FOUND` → exit 2
- `NOT_IMPLEMENTED` → exit 2
- `MISSING_REQUIRED` → exit 1
- `INVALID_FLAG` → exit 1
- `INVALID_ARGS` → exit 1
- `INVALID_INPUT` → exit 1
- `SESSION_NOT_FOUND` → exit 1
- All other errors → exit 1

---

## 5. Pagination Pattern

Commands that return lists MUST support pagination:

```json
{
  "success": true,
  "timestamp": "2026-01-22T10:30:00Z",
  "total_matches": 150,
  "offset": 20,
  "count": 10,
  "has_more": true,
  "items": [...],
  "_agent_hints": {
    "next_offset": 30,
    "pages_remaining": 12
  }
}
```

**Required Flags:**
- `--limit=N` - Max items to return (default varies by command)
- `--offset=N` - Skip first N items (default 0)

**Required Response Fields:**
- `total_matches` - Total count before pagination
- `offset` - Current offset echoed back
- `count` - Number of items in current response
- `has_more` - Boolean indicating more results available
- `_agent_hints.next_offset` - Next offset value for convenience

**Status/Snapshot/History Note:** These commands expose pagination under a `pagination` object:
`{limit, offset, count, total, has_more, next_cursor}`.

---

## 6. Array Fields

Critical arrays are ALWAYS present, even if empty:

```json
{
  "sessions": [],
  "agents": [],
  "messages": [],
  "hits": []
}
```

This allows safe iteration without null checks.

---

## 7. Optional Fields

Use `omitempty` for optional fields - they are absent when not applicable:

- `error`, `error_code`, `hint` - Only on error
- `_agent_hints` - Only when hints available
- `variant` - Only if agent has model variant
- `body` - Only when `--include-bodies` set

---

## 8. Agent Hints

Include `_agent_hints` object with actionable suggestions:

```json
{
  "_agent_hints": {
    "summary": "Brief human-readable summary",
    "suggested_action": "What to do next",
    "next_offset": 20,
    "pages_remaining": 5,
    "safer_alternative": "Alternative command if blocked",
    "warnings": ["Any issues to be aware of"]
  }
}
```

---

## 9. Filter Echo Pattern

Commands with multiple filters SHOULD echo the active filters:

```json
{
  "success": true,
  "filters": {
    "status": "open",
    "type": "error",
    "session": "myproject",
    "since": "2026-01-01",
    "until": null
  },
  "items": [...]
}
```

This helps agents verify their filters were applied correctly.

---

## 10. Verbose Flag Pattern

The `--verbose` flag is a global modifier that increases output detail.

**When to implement `--verbose`:**
- Safety checks - show analysis details
- Status commands - show extended metadata
- Commands where abbreviated vs detailed output makes sense

**Example (without --verbose):**
```json
{
  "success": true,
  "allowed": false,
  "severity": "high",
  "rationale": "Destructive command"
}
```

**Example (with --verbose):**
```json
{
  "success": true,
  "allowed": false,
  "severity": "high",
  "rationale": "Destructive command",
  "analysis": {
    "command_parsed": ["git", "reset", "--hard"],
    "flags_detected": ["--hard"],
    "risk_factors": ["discards uncommitted changes"]
  }
}
```

---

## 11. Documentation Requirements

Every robot command must document:

1. **Command interface** with examples
2. **Output schema** with JSON example
3. **Error response** with JSON example (including error_code)
4. **Modifier flags** table with scope (global/tool-specific)
5. **Exit codes** (must follow standard)
6. **Unit tests** (80% coverage target)

---

## 12. API Evolution

> **Note:** This project is in early development with no external users. We do not
> maintain backwards compatibility guarantees. See AGENTS.md for the authoritative
> policy: "We do not care about backwards compatibility—we're in early development
> with no users. We want to do things the RIGHT way with NO TECH DEBT."

- JSON output is the default format
- TOON format is opt-in via `--robot-format=toon`
- Schema changes are made as needed—additive changes are preferred but breaking changes are allowed
- Old prefixed flags may be removed without deprecation period
- If you depend on specific behavior, pin to a specific commit or version

---

## 13. Flag Deprecation Reference

The following prefixed flags are deprecated. Use the canonical unprefixed form:

### CASS Flags
| Deprecated | Canonical |
|------------|-----------|
| `--cass-limit` | `--limit` |
| `--cass-since` | `--since` |
| `--cass-agent` | `--agent` |
| `--cass-workspace` | `--workspace` |

### JFP Flags
| Deprecated | Canonical |
|------------|-----------|
| `--jfp-category` | `--category` |
| `--jfp-tag` | `--tag` |

---

## 14. New Robot Command PR Checklist

Use this checklist when adding or modifying a robot command:

- **Naming:** Global commands are bool flags; session-scoped commands use `=SESSION`.
- **Modifiers:** Prefer global unprefixed flags (`--limit`, `--since`, `--type`). Keep deprecated prefixed aliases when standardizing.
- **Output Envelope:** Always include `success`, `timestamp`, and error fields (`error`, `error_code`, `hint`) per the standard schema.
- **Arrays:** Critical arrays are always present (empty slice, not null or omitted).
- **Pagination:** For list outputs, include `total_matches`, `offset`, `count`, `has_more`, and `_agent_hints.next_offset`.
- **Filters:** Echo active filters in a `filters` object when multiple filters are supported.
- **Errors & Exit Codes:** Use standard error codes and map to exit code 1 or 2 as specified.
- **Determinism:** Ensure stable ordering for arrays and schema fields (especially in JSON).
- **Docs:** Add/refresh examples and schema notes in this document; ensure `--robot-help` points here.
- **Capabilities:** Update `--robot-capabilities` output/schema if new fields or commands are added.
- **Tests:** Add unit tests for flag parsing, validation, and output; add/update E2E script with required log prefix and exit-code assertions.

### Tokens Flags
| Deprecated | Canonical |
|------------|-----------|
| `--tokens-days` | `--days` |
| `--tokens-since` | `--since` |
| `--tokens-group-by` | `--group-by` |
| `--tokens-session` | `--session` |
| `--tokens-agent` | `--agent` |

### History Flags
| Deprecated | Canonical |
|------------|-----------|
| `--history-pane` | `--pane` |
| `--history-type` | `--type` |
| `--history-last` | `--last` |
| `--history-since` | `--since` |
| `--history-stats` | `--stats` |

### Activity Flags
| Deprecated | Canonical |
|------------|-----------|
| `--activity-type` | `--type` |

### Wait Flags
| Deprecated | Canonical |
|------------|-----------|
| `--wait-timeout` | `--timeout` |
| `--wait-type` | `--type` |
| `--wait-panes` | `--panes` |
| `--wait-poll` | `--poll` |
| `--wait-any` | `--any` |
| `--wait-exit-on-error` | `--exit-on-error` |
| `--wait-transition` | `--transition` |

### Route Flags
| Deprecated | Canonical |
|------------|-----------|
| `--route-type` | `--type` |
| `--route-strategy` | `--strategy` |
| `--route-exclude` | `--exclude` |

### Files Flags
| Deprecated | Canonical |
|------------|-----------|
| `--files-window` | `--window` |
| `--files-limit` | `--limit` |

### Inspect Flags
| Deprecated | Canonical |
|------------|-----------|
| `--inspect-index` | `--index` |
| `--inspect-lines` | `--lines` |
| `--inspect-code` | `--code` |

### Metrics Flags
| Deprecated | Canonical |
|------------|-----------|
| `--metrics-period` | `--period` |

### Alerts Flags
| Deprecated | Canonical |
|------------|-----------|
| `--alerts-severity` | `--severity` |
| `--alerts-type` | `--type` |
| `--alerts-session` | `--session` |

### Beads Flags
| Deprecated | Canonical |
|------------|-----------|
| `--beads-status` | `--status` |
| `--beads-priority` | `--priority` |
| `--beads-assignee` | `--assignee` |
| `--beads-type` | `--type` |
| `--beads-limit` | `--limit` |

### Summary/Diff Flags
| Deprecated | Canonical |
|------------|-----------|
| `--summary-since` | `--since` |
| `--diff-since` | `--since` |

### Triage/Analysis Flags
| Deprecated | Canonical |
|------------|-----------|
| `--triage-limit` | `--limit` |
| `--attention-limit` | `--limit` |
| `--hotspots-limit` | `--limit` |
| `--relations-limit` | `--limit` |
| `--relations-threshold` | `--threshold` |
| `--file-beads-limit` | `--limit` |

### Ack Flags
| Deprecated | Canonical |
|------------|-----------|
| `--ack-timeout` | `--timeout` |
| `--ack-poll` | `--poll` |

### Save Flags
| Deprecated | Canonical |
|------------|-----------|
| `--save-output` | `--output` |

### Replay Flags
| Deprecated | Canonical |
|------------|-----------|
| `--replay-id` | `--id` |
| `--replay-dry-run` | `--dry-run` |

### Provider Flags
| Deprecated | Canonical |
|------------|-----------|
| `--account-status-provider` | `--provider` |
| `--accounts-list-provider` | `--provider` |
| `--quota-check-provider` | `--provider` |

### Verbose Flags
| Deprecated | Canonical |
|------------|-----------|
| `--is-working-verbose` | `--verbose` |
| `--agent-health-verbose` | `--verbose` |
| `--smart-restart-verbose` | `--verbose` |

### Palette Flags
| Deprecated | Canonical |
|------------|-----------|
| `--palette-session` | `--session` |
| `--palette-category` | `--category` |
| `--palette-search` | `--search` |

### Dismiss Flags
| Deprecated | Canonical |
|------------|-----------|
| `--dismiss-session` | `--session` |
| `--dismiss-all` | `--all` |

### Interrupt Flags
| Deprecated | Canonical |
|------------|-----------|
| `--interrupt-msg` | `--msg` |
| `--interrupt-all` | `--all` |
| `--interrupt-force` | `--force` |
| `--interrupt-no-wait` | `--no-wait` |
| `--interrupt-timeout` | `--timeout` |

### Pipeline Flags
| Deprecated | Canonical |
|------------|-----------|
| `--pipeline-session` | `--session` |
| `--pipeline-vars` | `--vars` |
| `--pipeline-dry-run` | `--dry-run` |
| `--pipeline-background` | `--background` |

### Diagnose Flags
| Deprecated | Canonical |
|------------|-----------|
| `--diagnose-fix` | `--fix` |
| `--diagnose-brief` | `--brief` |
| `--diagnose-pane` | `--pane` |

### Markdown Flags
| Deprecated | Canonical |
|------------|-----------|
| `--md-compact` | `--compact` |
| `--md-session` | `--session` |
| `--md-sections` | `--sections` |
| `--md-max-beads` | `--max-beads` |
| `--md-max-alerts` | `--max-alerts` |

### Bulk-Assign Flags
| Deprecated | Canonical |
|------------|-----------|
| `--bulk-strategy` | `--strategy` |
| `--skip-panes` | `--skip` |
| `--prompt-template` | `--template` |

---

## 15. JSON Schema Generation

NTM provides built-in JSON Schema generation for all robot command outputs. This enables:

- **Type-safe integration** - Generate client types from schemas
- **Validation** - Validate responses against canonical schemas
- **Documentation** - Auto-generate API docs from schemas

### Usage

```bash
# Simple form (recommended)
ntm --schema status              # Schema for status output
ntm --schema all                 # All available schemas

# Long form (equivalent)
ntm --robot-schema=status
ntm --robot-schema=all
```

### Available Schema Types

| Type | Description | Command |
|------|-------------|---------|
| `status` | Full system status | `--robot-status` |
| `snapshot` | Unified state dump | `--robot-snapshot` |
| `version` | Version information | `--robot-version` |
| `spawn` | Session creation | `--robot-spawn` |
| `send` | Message delivery | `--robot-send` |
| `interrupt` | Agent interruption | `--robot-interrupt` |
| `tail` | Pane output capture | `--robot-tail` |
| `ack` | Send acknowledgment | `--robot-ack` |
| `inspect` | Pane inspection | `--robot-inspect-pane` |
| `ensemble` | Ensemble state | `--robot-ensemble` |
| `ensemble_spawn` | Ensemble creation | `--robot-ensemble-spawn` |
| `beads_list` | Bead listing | `--robot-beads-list` |
| `assign` | Work assignment | `--robot-assign` |
| `triage` | Triage analysis | `--robot-triage` |
| `health` | Health check | `--robot-health` |
| `diagnose` | Diagnostic report | `--robot-diagnose` |
| `agent_health` | Agent health | `--robot-agent-health` |
| `is_working` | Working state | `--robot-is-working` |
| `all` | All schemas | - |

### Example Output

```bash
ntm --schema status | jq '.schema.properties | keys'
[
  "_meta",
  "agent_mail",
  "alerts",
  "beads",
  "error",
  "error_code",
  "generated_at",
  "sessions",
  "success",
  "summary",
  "system",
  "timestamp",
  "version"
]
```

### Schema Versioning

All schemas include:
- `$schema`: JSON Schema draft version (draft-07)
- `title`: Human-readable schema title
- Schema output includes `version` field (currently `1.0.0`)

---

## Quick Reference Card

```
GLOBAL COMMANDS (bool flags)
  --robot-status          List all sessions
  --robot-version         Version info
  --robot-snapshot        Unified state dump
  --robot-capabilities    API discovery
  --schema=TYPE           JSON Schema generation

SESSION COMMANDS (=SESSION syntax)
  --robot-send=S          Send prompts
  --robot-tail=S          Capture output
  --robot-wait=S          Wait for state
  --robot-spawn=S         Create session

GLOBAL MODIFIERS (unprefixed)
  --limit=N               Max results
  --offset=N              Pagination offset
  --since=DATE            Date filter
  --query=Q               Search query
  --type=T                Type filter
  --panes=1,2             Pane filter
  --all                   Include user pane (default: agent panes only)
  --timeout=D             Timeout
  --verbose               Detailed output
  --dry-run               Preview mode

OUTPUT FORMAT
  --robot-format=json     JSON (default)
  --robot-format=toon     Token-efficient
  --robot-markdown        Markdown tables
  --robot-terse           Single-line state
```

---

*Last updated: 2026-03-26*
*Reference: bd-3045p, bd-12nbo, bd-j9jo3.9.4*
