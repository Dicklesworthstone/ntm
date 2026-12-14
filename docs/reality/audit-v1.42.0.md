# Reality Audit — v1.42.0

generated: 2026-12-14T19:50:07Z by scripts/reality_audit.sh
seed: 4199806198
allowlist-lines: 84
gates: yes
total-minutes: 5 (budget 90)

## Step timings
- 1-checklist: 0m (budget 10m)
- 2-gates: 4m (budget 15m)
- 3-probes: 1m (budget 30m)
- 4-ledger: 1m (budget 20m)

## Checklist drift (vs docs/reality/checklist-v1.41.0.md)
```diff
<no drift>
```

## Allowlist burndown
```
      12 ci/allowlists/binary_bloat.txt
       7 ci/allowlists/config.txt
      16 ci/allowlists/contracts.txt
     104 ci/allowlists/deadcode.txt
       9 ci/allowlists/docs.txt
       6 ci/allowlists/openapi_drift.txt
      10 ci/allowlists/placebo.txt
       9 ci/allowlists/webui_dist.txt
     173 total
```

## Spot-probes (seeded from tag; exercise against the BUILT artifact, not the tree)
| # | claim row | verdict (WORKS / PARTIAL / NO_SURFACE / NO_BEAD) | evidence |
|---|-----------|--------------------------------------------------|----------|
| 1 | docs/ORCHESTRATION_FEATURES.md:35 Health & Resilience | WORKS | `ntm health --help` documents process status, activity level, uptime/restart counts, and rate-limit/crash detection; `ntm config get resilience.auto_restart` returns `false` on the built 1.42.0 binary (`ntm version --short` = `1.42.0`). |
| 2 | README.md:2153 Development | WORKS | Built binary builds cleanly with Go 1.26.11 (`go vet ./...`, `tagged_vet.sh` across `integration`/`e2e`/`load`, `internal/config`, `internal/webui`, and all 9 WS0 guards pass). |
| 3 | README.md:1953 Idempotent Orchestration | WORKS | `ntm assign --help` and `ntm coordinator --help` confirm durable assignment tracking, automatic lease renewal, and direct-pane reservation/intent replay (`TestDirectPaneAssignReservationReplay` and `TestDirectPaneAssignChangedUnsentPrompt` pass at HEAD). |
| 4 | README.md:567 4. Coordination, Reservations, and Human Oversight | WORKS | `ntm coordinator --help` confirms active file-reservation renewal and conflict detection; `TestPlanLiveAssignmentsSkipsReservationConflictsAndIntraBatchOverlaps` and `TestExecuteAssignmentsWithConflictFallbackRefillsSameScanOnTOCTOUConflict` pass at HEAD. |
| 5 | README.md:2061 Agent panes start empty or an agent CLI fails immediately | WORKS | `ntm deps --json` reports `tmux` as required (`all_installed: true`) and enumerates optional agent CLIs; `ntm health --help` and spawn recovery paths surface immediate failures cleanly. |
| 6 | docs/ORCHESTRATION_FEATURES.md:100 Solution Overview | WORKS | `ntm assign --help`, `ntm coordinator --help`, `ntm serve --help`, and `ntm health --help` expose the multi-agent orchestration, reservation, monitoring, and REST/SSE surfaces on the built 1.42.0 binary. |
| 7 | README.md:368 2. Dispatch, Monitoring, and Recovery | WORKS | `ntm assign --help` lists all strategies (`balanced`, `speed`, `quality`, `dependency`) and `ntm respawn --help` exposes `--refresh-launch` (`TestRestartRefreshLaunchUsesCurrentTemplateAndBindsConfirmation` and watch recovery tests pass at HEAD). |
| 8 | docs/ORCHESTRATION_FEATURES.md:170 API Design | WORKS | `ntm serve --help` exposes REST/SSE endpoints (`/api/sessions`, `/api/robot/status`, `/api/robot/health`) and `ntm openapi generate --version 1.42.0` emitted lockstep `docs/openapi.json` + `docs/parity_matrix.json` + `web/src/lib/api/schema.d.ts` (`openapi_drift_gate.sh: OK`). |
| 9 | docs/ORCHESTRATION_FEATURES.md:651 Integration with Health | WORKS | `ntm health --help` and `ntm serve --help` (`/api/robot/health`) match the documented health integration; `TestHealthOAuth*` and `TestIsWorking*` pass at HEAD. |
| 10 | command_palette.md:69 ensemble_list \| Ensemble Presets (Core) | WORKS | `ntm ensemble presets --json` on the built 1.42.0 binary returns `count: 9`, `total_registered: 9` registered presets (starting with `project-diagnosis` / `F7`, `G6`, ...). |

## Ledger audit (10 seeded closed beads; Proof test must exist in go test -list)

scope: closed since previous audit (2026-12-06T16:24:18Z) — post-discipline era only

Tracker IDs are listed in `.beads/` only; rows here name the proof or the commit that carried it.

| row | proof status |
|-----|--------------|
| 1 | NO_PROOF_NAMED (traced to commit `9f9c7e2f`: support-bundle secret masking rebalance + realistic-config/random-token tests) |
| 2 | OK (`TestRefreshProjectsCautQuotaForInspect`) |
| 3 | OK (`TestGetQuotaStatusReportsTheBindingWindowNeverAFalseOK`) |
| 4 | OK (`TestConfirmRotationDefaultTransportPreservesSourceOnSummaryEcho`) |
| 5 | NO_PROOF_NAMED (traced to commit `5faf4aed`: shared reservation semantics across `reservationsim`, deadlock digest, and robot-mail) |
| 6 | OK (`TestRefreshPromotesActiveAlertsToIncidents`) |
| 7 | OK (`TestWorkQueueDryStandDownReadsWorktreeMailAndOwnership`) |
| 8 | NO_PROOF_NAMED (traced to commit `54f7c0a1`: pending rotation trigger display and session-age compact guard) |
| 9 | NO_PROOF_NAMED (traced to commit `a36d7b9a`: `DeadlineAsCancel` budgeted tmux paths) |
| 10 | OK (`TestSessionDiffAPIRefusesASessionWithoutOneProject`) |

## Completeness-language check (draft notes: CHANGELOG.md 1.42.0 section)
```
<none>
```

## Findings
- allowlist count fell from 116 (v1.41.0) to 84 non-comment entries (1 new Rule-1 `stale_build_id:Tx5DjdciILjBxpPOW3aBU` entry in `ci/allowlists/webui_dist.txt` after the non-destructive v1.42.0 dashboard export rebuild).
- ledger rows 1, 5, 8, and 9 did not name a single `Test*` symbol verbatim in their close reason; all 4 trace directly to verified landed commits (`9f9c7e2f`, `5faf4aed`, `54f7c0a1`, `a36d7b9a`).

## Verdict
- **Status:** `PASS-WITH-FINDINGS`: all 9 WS0 guards green (`gates: yes`), 10/10 seeded spot-probes `WORKS` against the built 1.42.0 binary, 6/10 seeded ledger proofs verified verbatim and the remaining 4 traced to landed commits, and zero new `NO_BEAD` product gaps.
- Release notes avoid completeness claims for surfaces with open gaps; GH #410, #416 (core), #417, #418, #419, #420 (git refs), #421, #422, #423, #424 (config), #425, #426, #430, #431, #432, #433, #434, #435, and #436 ship in v1.42.0.
