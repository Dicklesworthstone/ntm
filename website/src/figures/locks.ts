import { $, embedded, engine, esc, type DemoCalls, type Engine } from "./lib";
import { liveTabLinks } from "./_live-tab";

/**
 * Reservations in one session: leases that NTM renews and releases, the pre-commit guard, the risk advisor behind
 * `ntm locks advise`, the deadlock check behind `ntm locks list --check-deadlocks`, and approval-gated force release.
 * Which reservation covers a staged file is decided by NTM's own matcher (engine globMatch, internal/reservationpath),
 * each risk score by internal/reservationsim (adviseReservations) and each wait cycle by the coordinator's detector
 * (detectDeadlocks), all in the engine's worker; the build printed the first answers with the same Go. Guard lines
 * follow the format strings in internal/cli/guards_check.go; renewal follows internal/coordinator/assign.go (one-hour
 * leases, renewed 15 minutes before they lapse, released when the task closes).
 */
export type Advice = DemoCalls["adviseReservations"][1];
export type Dead = DemoCalls["detectDeadlocks"][1];

export interface Lease {
  id: number;
  holder: string;
  pane: string;
  pattern: string;
  exclusive: boolean;
  /** The task the lease belongs to; NTM renews and releases only assignment leases. */
  bead?: string;
  /** Minutes from the scene's start; negative is before it. */
  created: number;
  expires: number;
}
export interface Scene {
  start: string;
  leases: Lease[];
  /** Holders who went quiet, and the minute (from the start) they last did anything; the rest are working now. */
  quiet: Record<string, number>;
  colours: Record<string, string>;
  file: string;
  edges: DemoCalls["detectDeadlocks"][0]["edges"];
}
/** What the build computed with the same Go, for the first frame and for browsers that cannot run the engine. */
export interface Printed {
  advice: Advice;
  match: Record<string, boolean>;
  dead: Dead;
}

export const at = (sc: Scene, min: number) => new Date(Date.parse(sc.start) + min * 60_000).toISOString().replace(".000Z", "Z");
const hhmm = (sc: Scene, min: number) => at(sc, min).slice(11, 16);

export function adviceInput(sc: Scene, leases: Lease[], clock: number, down: boolean): DemoCalls["adviseReservations"][0] {
  return {
    reservations: leases.map((l) => ({
      id: l.id,
      path_pattern: l.pattern,
      agent_name: l.holder,
      exclusive: l.exclusive,
      ...(l.bead ? { reason: l.bead } : {}),
      created_at: at(sc, l.created),
      expires_at: at(sc, l.expires),
    })),
    now: at(sc, clock),
    // Everyone is at work right now, except a holder who went quiet earlier.
    holder_last_active: Object.fromEntries([...new Set(leases.map((l) => l.holder))].map((h) => [h, at(sc, sc.quiet[h] ?? clock)])),
    ...(down ? { agent_mail_unavailable: true, agent_mail_error: "connection refused" } : {}),
  };
}

const RISK: Record<string, string> = { low: "Low", medium: "Medium", high: "High", critical: "Critical" };
const ACTION: Record<string, string> = { renew: "renew", message_holder: "message the holder", narrow_reservation: "narrow it", ask_human: "ask a person" };
const EVIDENCE: Record<string, string> = {
  exclusive_reservation: "exclusive",
  stale_reservation: "held over 2 h",
  short_ttl: "under 15 min left",
  expired_ttl: "expired",
  broad_path_pattern: "broad pattern",
  inactive_holder: "holder idle over 1 h",
  stale_in_progress_context: "stale task",
  overlapping_reservation: "overlaps another",
  low_confidence_high_risk: "unsure: ask",
  low_risk: "nothing to act on",
};

/** The leases, one row each: who holds what, the hour of lease left, and the advisor's score for it. */
export function boardView(sc: Scene, leases: Lease[], clock: number, advice: Advice | undefined) {
  const rec = new Map((advice?.recommendations ?? []).map((r) => [r.reservation_id, r]));
  const rows = leases
    .map((l) => {
      const left = l.expires - clock;
      const r = rec.get(l.id);
      const pct = Math.max(0, Math.min(100, (left / 60) * 100));
      return `<li class="lz${left <= 15 ? " low" : ""}" style="--agent:${sc.colours[l.pane] ?? "#cdd6f4"}">
<p class="lz-who"><span class="lz-id">#${l.id}</span><b>${esc(l.holder)}</b><span>${esc(l.pane)}</span></p>
<p class="lz-what"><code>${esc(l.pattern)}</code><span>${l.exclusive ? "exclusive" : "shared"}${l.bead ? ` · ${esc(l.bead)}` : " · no task"}</span></p>
<div class="lz-lease" title="${esc(`Expires ${hhmm(sc, l.expires)}`)}"><span class="lz-bar"><i style="width:${pct}%"></i><s aria-hidden="true"></s></span><span class="lz-left">${left > 0 ? `${left} min left` : "lapsed"}</span></div>
${
  r
    ? `<div class="lz-risk r-${esc(r.risk)}" title="${esc(`risk ${r.risk_score}, confidence ${r.confidence.toFixed(2)}, action ${r.action}`)}"><p><b>${r.risk_score}</b><span>${RISK[r.risk] ?? esc(r.risk)}</span></p><p class="lz-act">${r.risk === "low" ? "nothing urgent" : esc(ACTION[r.action] ?? r.action)}</p></div><p class="lz-ev">${r.reason_codes.map((c) => `<span>${esc(EVIDENCE[c] ?? c)}</span>`).join("")}</p>`
    : `<div class="lz-risk r-none"><p><b>–</b><span>${advice && !advice.agent_mail_available ? "No data" : "…"}</span></p></div>`
}</li>`;
    })
    .join("");
  const warn = advice?.warnings?.length ? `<p class="lz-warn">${advice.warnings.map(esc).join(" · ")}: the advisor scores nothing it cannot see.</p>` : "";
  return `<ol class="lz-list">${rows}</ol>${warn}`;
}

/* ---------- The page ---------- */

const fmt = (ms: number) => `${ms < 0.1 ? "<0.1" : ms < 10 ? ms.toFixed(1) : ms.toFixed(0)} ms · Go → wasm`;

export default function mount(root: HTMLElement) {
  const sc = embedded<Scene>(root, "scene");
  const printed = embedded<Printed>(root, "printed");
  const board = $("[data-board]", root);
  const actions = $("[data-actions]", root);
  const log = $("[data-log]", root);
  const clockEl = $("[data-clock]", root);
  const time = $("[data-time]", root);
  const parity = $("[data-parity]", root);
  const live: Promise<Engine | undefined> = engine().then(
    (e) => e,
    (err) => {
      console.error(err);
      return undefined;
    },
  );

  let leases: Lease[] = [];
  let clock = 0;
  let approval: "none" | "pending" | "approved" | "spent" = "none";
  let advice: Advice | undefined = printed.advice;
  let down = false;
  let strict = true;
  const fresh = () => {
    leases = sc.leases.map((l) => ({ ...l }));
    clock = 0;
    approval = "none";
    advice = printed.advice;
  };

  const c = (t: string) => `<span class="c">${esc(t)}</span>`;
  const err = (t: string) => `<span class="no-text">${esc(t)}</span>`;
  const ok = (t: string) => `<span class="ok-text">${esc(t)}</span>`;
  const warn = (t: string) => `<span class="warn-text">${esc(t)}</span>`;
  const note = (t: string) => `\n<span class="note">${esc(t)}</span>`;

  function badge(ms: number | undefined, what: string, state: "match" | "differ" | "yours" | "build") {
    time.dataset.state = ms === undefined ? "" : "live";
    $("[data-what]", time).textContent = what;
    $("[data-ms]", time).textContent = ms === undefined ? "printed at build" : fmt(ms);
    parity.dataset.state = state;
    parity.textContent = { match: "✓ Same answer as the build", differ: "Differs from the build", yours: "Answered live", build: "Printed at build by the same Go" }[state];
  }

  /** The advisor over the leases as they are now, once the engine answers; the board redraws with it. */
  let asked = 0;
  function advise() {
    const n = ++asked;
    void live.then(async (e) => {
      if (!e) return;
      try {
        const [a, ms] = await e.timed.adviseReservations(adviceInput(sc, leases, clock, down));
        if (n !== asked) return;
        advice = a;
        badge(ms, "reservationsim · adviseReservations", "yours");
        draw();
      } catch (err) {
        console.error(err);
      }
    });
  }

  /**
   * Which active exclusive reservations, held by someone else, cover the file. NTM's matcher decides: the build's
   * answers draw the log at once, and the engine's answers, asked here, replace them and are checked against them.
   */
  const matches = { ...printed.match };
  function covering(who: string, file: string) {
    return leases.filter((l) => l.exclusive && l.expires > clock && l.holder !== who && matches[`${l.pattern}\n${file}`]);
  }
  function verifyCommit(who: string) {
    void live.then(async (e) => {
      if (!e) return badge(undefined, "reservationpath · globMatch", "build");
      let ms = 0;
      let differ = false;
      for (const l of leases) {
        try {
          const [r, t] = await e.timed.globMatch({ pattern: l.pattern, path: sc.file });
          ms += t;
          const key = `${l.pattern}\n${sc.file}`;
          if (matches[key] !== r.matches) differ = true;
          matches[key] = r.matches;
        } catch (err) {
          console.error(err);
        }
      }
      badge(ms, "reservationpath · globMatch", differ ? "differ" : "match");
      if (differ) log.innerHTML = commit(who).replace(/^\n/, "");
    });
  }

  function commit(who: string) {
    const file = sc.file;
    const head = `${c(`${who}$ git commit -m "webhooks: sender retries"`)}\n`;
    if (down) {
      return strict
        ? head +
            err("[ntm-guard] BLOCKED: Agent Mail reservation check failed and NTM_GUARD_STRICT=1 (fail-closed): connection refused") +
            "\n" +
            err("error: commit blocked: Agent Mail unreachable and NTM_GUARD_STRICT=1 requires a completed reservation check") +
            note("Strict mode fails closed: no reservation check, no commit.")
        : head +
            warn("[ntm-guard] WARN: Agent Mail unreachable (connection refused) — allowing commit WITHOUT reservation check (degraded mode)") +
            "\n" +
            warn("[ntm-guard] WARN: degraded runs are recorded; see 'ntm doctor'. Set NTM_GUARD_STRICT=1 to fail closed.") +
            note("Without strict mode the guard warns, lets the commit through and records the run for ntm doctor.");
    }
    const hits = covering(who, file);
    if (hits.length)
      return (
        head +
        hits.map((h) => err(`[ntm-guard] CONFLICT: ${file} is reserved by ${h.holder} (reservation #${h.id}, pattern "${h.pattern}", expires ${at(sc, h.expires)})`)).join("\n") +
        "\n" +
        err("[ntm-guard] Resolve with the holder or release the reservation (ntm mail), then retry the commit.") +
        "\n" +
        err(`error: commit blocked: ${hits.length} staged file(s) conflict with active Agent Mail file reservations`) +
        note(`NTM’s matcher found ${file} inside ${hits.map((h) => h.pattern).join(", ")}. The commit is refused and the holder named, so ${who} asks ${hits[0]!.holder} instead of overwriting their work.`)
      );
    const own = leases.find((l) => l.holder === who && l.exclusive);
    return (
      head +
      ok("[ntm-guard] Pre-commit check passed (1 staged file(s), no reservation conflicts)") +
      note(own ? `${who} holds ${own.pattern} itself, so its own commit goes through.` : "Nobody else holds a reservation that covers this file.")
    );
  }

  function tick() {
    clock += 15;
    const lines: string[] = [];
    for (const l of [...leases]) {
      const left = l.expires - clock;
      if (left <= 0) {
        leases = leases.filter((x) => x !== l);
        lines.push(warn(`#${l.id} (${l.holder}, ${l.pattern}) lapsed at ${hhmm(sc, l.expires)}: no task owns it, so NTM left it to its holder.`));
      } else if (left <= 15 && l.bead) {
        l.expires = clock + 60;
        lines.push(ok(`Renewed #${l.id} (${l.holder}, ${l.pattern}) until ${hhmm(sc, l.expires)}: ${l.bead} is still open and the lease was ${left} min from lapsing.`));
      }
    }
    advise();
    return (
      c(`${hhmm(sc, clock)}  session monitor`) +
      "\n" +
      (lines.length ? lines.join("\n") : ok("Every lease has more than 15 minutes left. Nothing to renew.")) +
      note("NTM renews the hour-long lease of every open task 15 minutes before it lapses, and releases it when the task closes.")
    );
  }

  /** The wait cycle: the build's answer at once, then the engine's, checked against it. */
  function deadlock(d = printed.dead, verify = true) {
    const cmd = c("$ ntm locks list payments --check-deadlocks") + "\n";
    if (verify)
      void live.then(async (e) => {
        if (!e) return badge(undefined, "coordinator · detectDeadlocks", "build");
        try {
          const [r, ms] = await e.timed.detectDeadlocks({ edges: sc.edges, now: at(sc, 0) });
          const match = JSON.stringify(r.cycles) === JSON.stringify(printed.dead.cycles);
          badge(ms, "coordinator · detectDeadlocks", match ? "match" : "differ");
          if (!match) log.innerHTML = deadlock(r, false).replace(/^\n/, "");
        } catch (err) {
          console.error(err);
        }
      });
    const waits = sc.edges.map((e) => `${e.waiter} waits for ${e.holder} (${e.resource})`).join("\n");
    if (!d.cycles.length) return cmd + waits + "\n" + ok(`Deadlock check: no reservation cycles detected (${d.node_count} nodes, ${d.edge_count} edges)`);
    return (
      cmd +
      waits +
      "\n" +
      warn(`POSSIBLE DEADLOCK: ${d.cycles.length} reservation wait cycle(s) (advisory creation-order heuristic; confirm with the holders before releasing)`) +
      d.cycles
        .map(
          (cy) =>
            "\n" +
            warn(`   Cycle: ${[...cy.participants, cy.participants[0]].join(" -> ")}`) +
            (cy.resources?.length ? "\n" + warn(`   Contested: ${cy.resources.join(", ")}`) : "") +
            (cy.suggestion ? "\n" + warn(`   Suggestion: ${cy.suggestion}`) : ""),
        )
        .join("") +
      note("Each waits for a file the other holds, so neither would ever move. NTM names the cycle, the files in it and who to ask first.")
    );
  }

  const ACTIONS: [id: string, group: string, label: string, run: () => string][] = [
    [
      "g-commit",
      "Commit guard",
      `GreenCastle commits ${sc.file.split("/").pop()}`,
      () => {
        if (!down) verifyCommit("GreenCastle");
        return commit("GreenCastle");
      },
    ],
    [
      "b-commit",
      "Commit guard",
      "BlueLake commits the same file",
      () => {
        if (!down) verifyCommit("BlueLake");
        return commit("BlueLake");
      },
    ],
    ["wait", "Leases", "Fifteen minutes pass", tick],
    [
      "close",
      "Leases",
      "GreenCastle’s task closes",
      () => {
        const l = leases.find((x) => x.holder === "GreenCastle");
        if (!l) return note("GreenCastle holds nothing now.").trimStart();
        leases = leases.filter((x) => x !== l);
        advise();
        return c(`${hhmm(sc, clock)}  ${l.bead ?? "task"} closed`) + "\n" + ok(`NTM released #${l.id} (GreenCastle, ${l.pattern}).`) + note("A finished task stops guarding its files the moment it closes.");
      },
    ],
    ["dead", "Waits", "BlueLake and RedStone wait on each other", () => deadlock()],
    [
      "force",
      "Force release",
      "GreenCastle force-releases #41",
      () => {
        const cmd = c(`GreenCastle$ ntm locks force-release payments 41 --note "agent inactive"`) + "\n";
        const lease = leases.find((l) => l.id === 41);
        if (!lease) return cmd + err("error: reservation #41 is not active") + note("It was already released.");
        if (approval === "approved") {
          leases = leases.filter((l) => l.id !== 41);
          approval = "spent";
          advise();
          return cmd + ok(`Released reservation #41 (BlueLake, ${lease.pattern}). Approval ap-7f3 consumed.`) + note("The approval was spent on this one release. Running the command again would need a new one.");
        }
        if (approval === "pending") return cmd + warn("Approval ap-7f3 is still pending. Another operator must run: ntm approve ap-7f3") + note("Re-running the command does not bypass the pending request.");
        approval = "pending";
        return cmd + warn("Approval required (automation.force_release = approval). Filed request ap-7f3.") + "\n" + warn("Another operator must run: ntm approve ap-7f3") + note("Taking a lease from another agent waits for approval by default.");
      },
    ],
    [
      "self",
      "Force release",
      "GreenCastle approves its own request",
      () => {
        const cmd = c("GreenCastle$ ntm approve ap-7f3") + "\n";
        if (approval !== "pending") return cmd + err("error: no pending approval ap-7f3") + note("File a force-release first.");
        return cmd + err("error: SLB violation: approver cannot be the same as requester") + note("NTM compares the OS user, tmux pane, SLB session and agent name, so an agent cannot approve its own request from another shell.");
      },
    ],
    [
      "you",
      "Force release",
      "You approve it",
      () => {
        const cmd = c("you$ ntm approve ap-7f3") + "\n";
        if (approval !== "pending") return cmd + err("error: no pending approval ap-7f3") + note(approval === "spent" ? "That approval was already used." : "File a force-release first.");
        approval = "approved";
        return cmd + ok("Approved ap-7f3: force_release of reservation #41 in payments.") + note("Now re-run the force-release. It executes exactly once.");
      },
    ],
  ];

  function draw() {
    board.innerHTML = boardView(sc, leases, clock, advice);
    clockEl.textContent = hhmm(sc, clock);
  }

  const groups = [...new Set(ACTIONS.map((a) => a[1]))];
  actions.innerHTML = groups
    .map(
      (g) =>
        `<div class="lk-grp"><p class="micro">${esc(g)}</p><div class="presets">${ACTIONS.filter((a) => a[1] === g)
          .map(([id, , label]) => `<button type="button" class="preset" data-a="${id}">${esc(label)}</button>`)
          .join("")}</div></div>`,
    )
    .join("");
  root.addEventListener("click", (e) => {
    const b = (e.target as Element).closest<HTMLButtonElement>("[data-a]");
    if (!b) return;
    if (b.dataset.a === "reset") {
      fresh();
      draw();
      badge(undefined, "reservationsim · adviseReservations", "build");
      log.innerHTML = note(intro()).trimStart();
      first();
      return;
    }
    const a = ACTIONS.find(([id]) => id === b.dataset.a)!;
    log.innerHTML = a[3]().replace(/^\n/, "");
    draw();
  });
  for (const [name, set] of [
    ["down", (v: boolean) => (down = v)],
    ["strict", (v: boolean) => (strict = v)],
  ] as const) {
    const b = root.querySelector<HTMLButtonElement>(`[data-toggle="${name}"]`)!;
    b.addEventListener("click", () => {
      const v = b.getAttribute("aria-pressed") !== "true";
      b.setAttribute("aria-pressed", String(v));
      set(v);
      if (name === "down") advise();
    });
  }
  const intro = () => `${sc.leases.length} reservations in payments at ${hhmm(sc, 0)}. Commit, let time pass, or force a release.`;

  /** The printed risk report, asked again of the engine. */
  function first() {
    const n = ++asked;
    void live.then(async (e) => {
      if (!e) return;
      try {
        const [a, ms] = await e.timed.adviseReservations(adviceInput(sc, leases, clock, down));
        if (n !== asked) return;
        advice = a;
        badge(ms, "reservationsim · adviseReservations", JSON.stringify(a.recommendations) === JSON.stringify(printed.advice.recommendations) ? "match" : "differ");
        root.dataset.live = "";
        draw();
      } catch (err) {
        console.error(err);
      }
    });
  }
  liveTabLinks(root);
  fresh();
  draw();
  first();
}
