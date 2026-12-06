# Reality Audit — v1.41.0

generated: 2026-12-06T16:24:18Z by scripts/reality_audit.sh
seed: 2586068632
allowlist-lines: 116
gates: yes
total-minutes: 2 (budget 90)

## Step timings
- 1-checklist: 0m (budget 10m)
- 2-gates: 2m (budget 15m)
- 3-probes: 1m (budget 30m)
- 4-ledger: 1m (budget 20m)

## Checklist drift (vs docs/reality/checklist-v1.40.0.md)
```diff
<no drift>
```

## Allowlist burndown
```
   14 ci/allowlists/binary_bloat.txt
    7 ci/allowlists/config.txt
   16 ci/allowlists/contracts.txt
  105 ci/allowlists/deadcode.txt
    9 ci/allowlists/docs.txt
    6 ci/allowlists/openapi_drift.txt
   10 ci/allowlists/placebo.txt
   37 ci/allowlists/webui_dist.txt
  204 total
```

## Spot-probes (seeded from tag; exercise against the BUILT artifact, not the tree)
| # | claim row | verdict (WORKS / PARTIAL / NO_SURFACE / NO_BEAD) | evidence |
|---|-----------|--------------------------------------------------|----------|
| 1 | docs/ORCHESTRATION_FEATURES.md:825 Assignment-time injection | PARTIAL | `ntm assign --help` and `ntm coordinator assign --help` on the built binary list `--with-cass`, `--no-cass` and `--with-memory`. Enrichment before the durable intent is proven by `TestExecuteAssignmentsEnhancedEnrichesPromptBeforeRecordingIntent`, `TestDirectPaneAssignWithCASSRecoveryReplaysRecordedPrompt` and `TestBulkAssignWithCASSAndMemoryEnrichesPromptAndReplaysWithoutRequery` (all pass at this commit), but the probe environment had no CASS index, so injection was not exercised through the built binary. |
| 2 | README.md:2145 Limitations | WORKS | `ntm deps --json` reports `tmux` as the only required dependency (`"all_installed":true` with no agent CLI present); sessions are plain tmux sessions (row 3); `ntm serve` binds `127.0.0.1` with `auth_mode=local` (row 8). The Grok persona refusal is proven by `TestValidateGrokSpawnAcceptsPhaseTwoSurfacesRejectsPersona` and `TestValidateGrokAddAcceptsPhaseTwoSurfacesRejectsPersona` (pass at this commit); no Grok CLI was on PATH. |
| 3 | README.md:2118 Does NTM replace tmux? | WORKS | `ntm create rprobe --label=alpha --panes=1 --json` created `rprobe--alpha`, and `tmux list-sessions` on the private socket shows it as an ordinary tmux session (`windows=1`) whose pane runs the login shell. |
| 4 | README.md:2140 Does NTM preserve history and state? | WORKS | Against `rprobe--alpha`: `ntm checkpoint save -m reality-probe --no-git --json` wrote a checkpoint with `"scrollback_saved":true`; the new `--no-scrollback` save wrote one with `"scrollback_saved":false`; `ntm checkpoint list --json` returns both (`"success":true`). `ntm history --json` and `ntm timeline list --json` answer (`total_count` 0 in a fresh HOME), and `ntm audit list --json` lists the audit logs the probe's own commands wrote. |
| 5 | SKILL.md:348 Related Skills | WORKS | The built binary exposes the surfaces the listed skills pair with: `ntm --robot-capabilities --robot-format=json` (563 entries) includes the `mail` family, `cass-search` and `cass-context`, `triage` with `--from-bv`, the `bead-*` actions, and `bulk-assign` with `--reserve-files` and `--reservation-paths`. |
| 6 | command_palette.md:126 Git & Operations | WORKS | With the tagged `command_palette.md` beside `config.toml` (the documented lookup), `ntm --robot-palette --robot-format=json` returns 63 commands in 16 categories, including `git_commit` and `do_gh_flow` under "Git & Operations". Without the file the built-in palette has 35 commands, `git_commit` among them; the release archives do not ship `command_palette.md`. |
| 7 | README.md:2136 Can multiple swarms work on the same project? | WORKS | `ntm create rprobe --label=alpha` and `--label=beta` created `rprobe--alpha` and `rprobe--beta` for one project directory; `ntm list --json` returns both with `base_project` `rprobe` and their labels. Agent Mail and file reservations were not exercised (the probe environment points Agent Mail at a closed port). |
| 8 | SKILL.md:307 Serve API and Pipeline Surfaces | WORKS | `ntm serve --port 18737`: `GET /api/v1/openapi.json` is OpenAPI 3.1.0, `info.version` 1.41.0, 249 paths; the new `GET /api/v1/robot/snapshot?since=2026-12-06T00:00:00Z` returns 200 with a delta and `since=not-a-time` returns 400; `GET /api/v1/robot/activity?session=rprobe--alpha&agent_type=cc` returns 200; panes of a missing session return 404. `ntm openapi generate --help` and `ntm pipeline list --json` (`"success":true`) answer. |
| 9 | docs/ORCHESTRATION_FEATURES.md:357 Configuration | WORKS | After `ntm config init`: `ntm config get resilience.auto_restart` is `false` and `resilience.max_restarts` is `3`. A config holding the old `[health]` table fails to load as documented: `config load failed: ... unknown field(s): health, health.enabled`. |
| 10 | command_palette.md:55 create_tests \| Create Tests | WORKS | Same lookup as row 6: `--robot-palette` returns `create_tests` ("Create Tests", category "Coding & Development"). |

## Ledger audit (10 seeded closed beads; Proof test must exist in go test -list)

scope: closed since previous audit (2026-11-28T00:27:45Z) — post-discipline era only

Tracker IDs are listed in `.beads/` only; rows here name the proof or the commit that carried it.

| row | proof status |
|-----|--------------|
| 1 | OK (TestGolden_CoreSchemas) |
| 2 | NO_PROOF_NAMED (proofs traced, see Verdict: 1559fe2a) |
| 3 | NO_PROOF_NAMED (proofs traced, see Verdict: d9fd0b9e) |
| 4 | OK (TestMailAttentionReplayPreservesExactMessageIDs) |
| 5 | NO_PROOF_NAMED (proofs traced, see Verdict: 3e69187a, 303cf90d) |
| 6 | OK (TestRobotWaitStalledAfterQuietPolling) |
| 7 | NO_PROOF_NAMED (proofs traced, see Verdict: d9fd0b9e) |
| 8 | OK (TestExecuteAssignmentsCancellationReleasesUndeliveredAssignment) |
| 9 | OK (TestBackgroundJobCount) |
| 10 | OK (TestMessageTransportFailuresThroughCLI) |

## Completeness-language check (draft notes: CHANGELOG.md 1.41.0 section)
```
8: `--all-limited` (flag name)
9: `rotate --all-limited --dry-run` (flag name)
```

## Findings
- allowlist growth: 115 -> 116 entries since docs/reality/audit-v1.40.0.md — debt increased
- ledger rows 2, 3, 5 and 7 name no live Proof test in their close reasons (the proofs exist; see Verdict)
- draft notes: the only completeness-language matches are the `--all-limited` flag name

## Verdict
- **Status:** `PASS-WITH-FINDINGS`: WS0 guards green (`gates: yes`), 9/10 seeded spot-probes `WORKS` and 1 `PARTIAL` against the built `linux/amd64` binary, 6/10 seeded ledger proofs `OK` and the other 4 traced to existing tests, and the release notes make no completeness claim.
- **Probe binary:** a release-stamped `ntm` 1.41.0 `linux/amd64` built from `1e881abb` with the DSR build flags (`-trimpath`, `-tags ensemble_experimental`, `-s -w`, version, commit and date stamps, builder `dsr`). It ran in a fresh HOME with a private tmux socket, Agent Mail pointed at a closed port, and no `br`, `bv`, `cass` or agent CLIs on PATH. The tagged commit adds to `1e881abb` a CHANGELOG wording change, these two audit files, and three code commits: `5ef1b8b4` and `1d09cbbf` keep is-working's queued-message flag and agent-health's interactive-gate verdict correct under frame captures, and `a6fc3183` stops the completion detector from logging a shutdown as a rejected assignment. None of these surfaces is among the probed claims.
- **Baseline:** the script picks the previous checklist and audit by file mtime; in a fresh clone every file has the same mtime, so the v1.40.0 files were touched first to make them the baseline. Checklist drift against v1.40.0 is empty.
- **Allowlist growth 115 -> 116:** the one new entry is the `stale_build_id` line for the dashboard build this release's rebuild retired (`ci/allowlists/webui_dist.txt`); its directory stays tracked until its deletion is approved, like the earlier retired builds. No other allowlist grew.
- **Ledger rows without a named proof** (the close reasons describe the work and its validation runs instead of naming tests):
  - Row 2 (workflow prompt transport ownership, `1559fe2a`): `TestPipelineDeliveryFencesInputAndRetainsUncertainReceipt`, `TestPipelineDeliveryRetainsPlannedAgentGuard` and `TestPipelineDeliveryRejectsConflictingGuardWithoutPanic`, all passing at this commit.
  - Row 5 (rotation and failover lifecycle ownership, `3e69187a`, `303cf90d`): `TestWaitForShellPromptRefusesReplacementDuringReadinessCheck`, `TestOrchestrator_TerminateSessionRefusesReplacementBeforeInterrupt`, `TestAuthRestartDefaultClientGuardsQueuedLaunch` and `TestMailNudgeConcurrentDurableClaims`, all passing.
  - Rows 3 and 7 (prompt and interrupt fencing, `d9fd0b9e`): `TestShellDispatchFencesDelayedSubmission`, `TestAgentSubmissionVerificationPreservesRescueFailure`, `TestTMUXDelivererFencesEveryInputAfterPreparation`, `TestInterruptFencesOriginalPaneOwnership` and `TestPaneInterruptRetainsObservedOwnership` pass. Two more proofs from the same commit fail on Linux only, from fixture defects rather than product behavior, and pass on macOS: `TestTMUXDelivererRefusesLiveShellWrapperBeforeInput` checks the wrapper's argv immediately after `exec`, before Linux publishes `/proc/<pid>/cmdline` (it passes 20/20 once the fixture waits for argv); `TestRobotSendFencesDelayedSubmissionAndReplaysFailure` runs its fixture pane under the test harness's `/bin/sh` default shell, which on Debian-family systems is dash, and dash does not `exec` a lone command, so the pane presents as a shell wrapper and is refused (it passes with a bash default shell).
- **PARTIAL row 1** is a limit of the probe environment (no CASS index); the package tests that cover it pass at this commit.
- **New gaps without a bead:** none in product surfaces. The two Linux-only proof fixtures above, and the other tests whose fake agents are shell loops that `d9fd0b9e` now refuses on purpose, are test-side follow-ups.
- **Release notes:** the completeness-language check is clean apart from the `--all-limited` flag name. GitHub issues #389, #390, #392 to #409, #411 to #415, #417, #421, #427, #428 and #429 ship in this release (see CHANGELOG.md).
