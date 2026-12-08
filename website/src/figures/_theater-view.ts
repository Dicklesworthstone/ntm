/**
 * How the live console under the hero (#live) draws NTM's answers, shared by the build (src/theater.ts prints
 * each tab's first sample with the answer the engine gave at build) and the page (figures/theater.ts
 * draws the answers the engine computes in its worker). The same answer gives the same markup either way, so
 * the page's first answer replaces the printed one without a visible change.
 */
import { esc, type Bead, type DemoCalls } from "./lib";
import { RECOMMEND } from "./_recommend";

/* ---------- The samples src/theater.ts builds and answers at build, and hands to figures/theater.ts ---------- */

export interface Sample<I, O> {
  id: string;
  label: string;
  note?: string;
  input: I;
  output: O;
  /** The answer NTM's own test expects, where the sample is a test case. */
  want?: boolean;
}
/** internal/agent's reading of a pane: the page's check of the parser (engine/wasm check/parse). */
export interface Reading {
  type: string;
  working: boolean;
  idle: boolean;
  rate_limited: boolean;
  context_low: boolean;
  error: boolean;
  confidence: number;
  recommendation: string;
  context_remaining?: number;
  work_indicators?: string[];
  limit_indicators?: string[];
}
export interface Verdict {
  action: string;
  reason?: string;
  rule?: string;
  slb?: boolean;
}
export type PaneIn = DemoCalls["paneHealth"][0];
export type PaneOut = { parse: Reading; health: DemoCalls["paneHealth"][1] };
export type HandIn = DemoCalls["handOut"][0];
export type HandOut = DemoCalls["handOut"][1];
export type RedactOut = DemoCalls["redact"][1];
export type ToonOut = DemoCalls["toon"][1];
export type OverlapIn = DemoCalls["globOverlap"][0];
export type OverlapOut = DemoCalls["globOverlap"][1];
export type DeadIn = DemoCalls["detectDeadlocks"][0];
export type DeadOut = DemoCalls["detectDeadlocks"][1];
export interface Theater {
  now: string;
  pane: Sample<PaneIn, PaneOut>[];
  assign: Sample<HandIn, HandOut>[];
  policy: Sample<{ command: string }, Verdict>[];
  redact: Sample<{ text: string }, RedactOut>[];
  toon: Sample<{ json: string }, ToonOut>[];
  overlap: Sample<OverlapIn, OverlapOut>[];
  deadlock: Sample<DeadIn, DeadOut>[];
}

/* ---------- Small parts ---------- */

const yes = (on: boolean, good = true) => `<dd class="${on === good ? "t-ok" : "t-no"}">${on ? "yes" : "no"}</dd>`;
export const bytes = (s: string) => {
  const n = new TextEncoder().encode(s).length;
  return n < 1024 ? `${n} B` : `${(n / 1024).toFixed(1)} KB`;
};
export const lines = (s: string) => {
  const n = s.split("\n").length;
  return `${n} ${n === 1 ? "line" : "lines"}`;
};
const AGENT: Record<string, string> = { cc: "Claude Code", cod: "Codex", gmi: "Gemini", omp: "Oh My Pi", oc: "OpenCode" };
export const agentName = (t: string) => AGENT[t] ?? t;

/* ---------- 1. Read a pane: internal/agent, internal/health, internal/ratelimit ---------- */

const paneState = (r: Reading, crashed: boolean): [string, string] =>
  r.rate_limited ? ["limited", "Rate limited"] : crashed ? ["error", "Crashed"] : r.error ? ["error", "Error"] : r.working ? ["working", "Working"] : r.idle ? ["idle", "Idle"] : ["unknown", "Unknown"];

export function paneResult(o: PaneOut) {
  const r = o.parse;
  const h = o.health;
  const [cls, label] = paneState(r, h.crashed);
  const evidence = [...(r.work_indicators ?? []), ...(r.limit_indicators ?? [])];
  return `<div class="pr-top s-${cls}"><p class="pr-state"><i aria-hidden="true"></i>${label}</p><p class="pr-rec"><code>${esc(r.recommendation)}</code>${esc(RECOMMEND[r.recommendation] ?? "")}</p></div>
<dl class="th-checks">
<div><dt>At the prompt</dt>${yes(h.at_prompt)}</div>
<div><dt>Crashed</dt>${yes(h.crashed, false)}</div>
<div><dt>Rate limited</dt>${yes(h.rate_limited, false)}</div>
<div><dt>Agent</dt><dd>${esc(agentName(r.type))}</dd></div>
</dl>${
    h.rate_limited
      ? `<div class="pr-limit"><p class="micro">${h.reset_hint ? `Reset: <b>${esc(h.reset_hint)}</b>` : "The provider's banner"}${h.wait_seconds ? ` · wait ${h.wait_seconds}s` : ""}</p><pre>${esc(h.banner ?? "")}</pre></div>`
      : h.issues.length
        ? `<ul class="pr-issues">${h.issues.map((i) => `<li><code>${esc(i.type)}</code>${esc(i.message)}</li>`).join("")}</ul>`
        : ""
  }
<div class="pr-ev"><p class="micro">Matched on screen</p><p>${evidence.length ? evidence.map((e) => `<code>${esc(e)}</code>`).join("") : '<span class="t-dim">no work or limit indicator</span>'}</p></div>
<div class="pr-conf"><span class="micro">Confidence</span><span class="th-meter"><i style="width:${Math.round(r.confidence * 100)}%"></i></span><b>${r.confidence.toFixed(2)}</b></div>`;
}

/* ---------- 2. Hand out work: internal/worksource and internal/assign ---------- */

const WHY: Record<string, string> = {
  container: "an epic: it holds the work, it is never sent to an agent",
  blocked: "waits for",
  operator_gated: "labelled human-gated: waits for a person",
  lifecycle_not_open: "done",
  assigned: "already claimed",
  mutex_held: "its mutex group is busy",
  mutex_conflict: "its mutex group is busy",
  deferred: "deferred",
  private: "private",
  reserved: "its files are reserved",
};

interface BeadView {
  b: Bead;
  state: "epic" | "done" | "ready" | "blocked" | "gated" | "held";
  why: string;
  to?: string;
}

function beadViews(input: HandIn, out: HandOut): BeadView[] {
  const ex = new Map(out.eligibility.excluded.map((x) => [x.id, x]));
  const to = new Map(out.plan.recommendations.map((r) => [r.bead_id, r.agent_id]));
  return input.beads.map((b) => {
    const x = ex.get(b.id);
    if (b.issue_type === "epic") return { b, state: "epic", why: WHY.container! };
    if (b.status === "closed") return { b, state: "done", why: "done" };
    if (!x) return { b, state: "ready", why: to.has(b.id) ? `to ${to.get(b.id)}` : "ready, waiting for a free pane", to: to.get(b.id) };
    if (x.reasons.includes("operator_gated")) return { b, state: "gated", why: WHY.operator_gated! };
    if (x.reasons.includes("blocked")) return { b, state: "blocked", why: `${WHY.blocked} ${(x.blocked_by ?? []).join(", ")}` };
    return { b, state: "held", why: x.reasons.map((r) => WHY[r] ?? r).join("; ") };
  });
}

/** Columns by dependency depth: a bead sits one column right of the deepest bead it waits for. */
function columns(beads: Bead[]) {
  const ids = new Set(beads.map((b) => b.id));
  const by = new Map(beads.map((b) => [b.id, b]));
  const depth = new Map<string, number>();
  const d = (id: string, seen = new Set<string>()): number => {
    if (depth.has(id)) return depth.get(id)!;
    if (seen.has(id)) return 0;
    seen.add(id);
    const deps = (by.get(id)?.dependencies ?? []).filter((x) => x.type === "blocks" && ids.has(x.depends_on_id));
    const v = deps.length ? 1 + Math.max(...deps.map((x) => d(x.depends_on_id, seen))) : 0;
    depth.set(id, v);
    return v;
  };
  const cols: Bead[][] = [];
  for (const b of beads) {
    if (b.issue_type === "epic") continue;
    (cols[d(b.id)] ??= []).push(b);
  }
  // The order localeCompare(…, "en", { numeric: true }) gives, from one collator rather than one per comparison.
  const order = (byId ??= new Intl.Collator("en", { numeric: true }));
  return cols.filter(Boolean).map((c) => c.sort((a, b) => order.compare(a.id, b.id)));
}
let byId: Intl.Collator | undefined;

const STATE: Record<BeadView["state"], string> = { epic: "Epic", done: "Done", ready: "Ready", blocked: "Blocked", gated: "Held", held: "Held" };

/** The beads, as columns of cards a visitor can close and reopen, and the panes they can idle or busy. */
export function handInput(input: HandIn, out: HandOut) {
  const views = new Map(beadViews(input, out).map((v) => [v.b.id, v]));
  const epic = input.beads.find((b) => b.issue_type === "epic");
  const card = (b: Bead) => {
    const v = views.get(b.id)!;
    return `<li><button type="button" class="bd s-${v.state}" data-bead="${esc(b.id)}" aria-pressed="${b.status === "closed"}" title="${esc(b.title)}"><span class="bd-id">${esc(b.id)}</span><span class="bd-t">${esc(b.title)}</span><span class="bd-s">${v.to ? `→ ${esc(v.to)}` : STATE[v.state]}</span></button></li>`;
  };
  const picks = new Map(out.plan.recommendations.map((r) => [r.agent_id, r.bead_id]));
  return `${epic ? `<p class="bd-epic"><span class="bd-id">${esc(epic.id)}</span>${esc(epic.title)}<span class="bd-s">Epic · never dispatched</span></p>` : ""}
<ol class="bd-cols">${columns(input.beads)
    .map((c) => `<li><ol class="bd-col">${c.map(card).join("")}</ol></li>`)
    .join("")}</ol>
<p class="micro th-sub">Panes</p><ul class="ag-row">${input.agents
    .map(
      (a) =>
        `<li><button type="button" class="ag${a.idle ? "" : " busy"}" data-agent="${esc(a.id)}" aria-pressed="${!a.idle}"><b>${esc(a.id)}</b><span>${esc(agentName(a.agent_type))} · ${Math.round((a.context_usage ?? 0) * 100)}% context</span><em>${a.idle ? (picks.has(a.id) ? `takes ${esc(picks.get(a.id)!)}` : "idle") : "busy"}</em></button></li>`,
    )
    .join("")}</ul>`;
}

const COMPONENTS: [keyof DemoCalls["handOut"][1]["plan"]["recommendations"][number]["score_components"], string][] = [
  ["graph_value", "Graph value"],
  ["unblock_impact", "Unblocks"],
  ["priority", "Priority"],
  ["capability", "Fit for the agent"],
  ["resource_fit", "Room in the pane"],
  ["fairness", "Fairness"],
];

export function handResult(input: HandIn, out: HandOut) {
  const recs = out.plan.recommendations;
  const views = beadViews(input, out);
  const waiting = views.filter((v) => v.state === "ready" && !v.to);
  const held = views.filter((v) => v.state === "gated" || v.state === "blocked" || v.state === "held");
  const done = views.filter((v) => v.state === "done").length;
  const title = new Map(input.beads.map((b) => [b.id, b.title]));
  return `<p class="as-sum"><b>${recs.length}</b> handed out <span class="sep"></span> <b>${out.eligibility.eligible_ids.length}</b> ready <span class="sep"></span> <b>${held.length}</b> held back <span class="sep"></span> <b>${done}</b> done</p>
${
  recs.length
    ? `<ol class="as-picks">${recs
        .map((r) => {
          const res = out.reservations[r.bead_id];
          const frees = out.graph[r.bead_id]?.unblocks_ids.length ?? 0;
          return `<li><p class="as-line"><b class="as-agent">${esc(r.agent_id)}</b><span class="as-arrow" aria-hidden="true">←</span><span class="as-bead"><code>${esc(r.bead_id)}</code>${esc(title.get(r.bead_id) ?? r.bead_title ?? "")}</span><span class="as-score" title="Planner score">${r.score.toFixed(2)}</span></p>
<ul class="as-bars">${COMPONENTS.map(([k, l]) => `<li><span>${k === "unblock_impact" ? `${l} ${frees}` : l}</span><span class="th-meter"><i style="width:${Math.round(r.score_components[k] * 100)}%"></i></span></li>`).join("")}</ul>
<p class="as-res">${res && res.paths.length ? `Reserves ${res.paths.map((p) => `<code>${esc(p)}</code>`).join(" ")}` : res?.refusal ? `Refused unclaimed: ${esc(res.refusal)}` : ""}</p></li>`;
        })
        .join("")}</ol>`
    : `<p class="as-none">${out.eligibility.eligible_ids.length ? "No idle pane to take the work." : "Nothing is ready: every open bead waits for another."}</p>`
}
${waiting.length ? `<p class="as-wait"><span class="micro">Ready, waiting for a free pane</span>${waiting.map((v) => `<code>${esc(v.b.id)}</code>`).join(" ")}</p>` : ""}
${held.length ? `<ul class="as-held">${held.map((v) => `<li><code>${esc(v.b.id)}</code>${esc(v.why)}</li>`).join("")}</ul>` : ""}`;
}

/* ---------- 3. Guard: internal/policy ---------- */

const ACTION: Record<string, [string, string]> = { block: ["block", "Blocked"], approve: ["approve", "Needs approval"], allow: ["allow", "Allowed"] };

export function policyResult(v: Verdict, command: string) {
  const [cls, label] = ACTION[v.action] ?? ACTION.allow!;
  return `<p class="pv-big v-${cls}"><i aria-hidden="true"></i>${label}</p>
<p class="pv-reason">${v.reason ? esc(v.reason) : command.trim() ? "No rule matched, so the command runs." : "Type a command."}</p>${v.slb ? `<p class="pv-slb">Needs a second person’s approval (SLB).</p>` : ""}${
    v.rule ? `<details class="pv-rule"><summary>The rule that matched</summary><code>${esc(v.rule)}</code></details>` : ""
  }`;
}

/* ---------- 4. Scrub secrets: internal/redaction ---------- */

const PLACEHOLDER = /\[REDACTED:([A-Z_]+):([0-9a-f]+)\]/g;

/** Marks each finding's text where it first appears after the one before, for the modes that leave the text as it was. */
function markMatches(text: string, matches: string[]) {
  let out = "";
  let from = 0;
  for (const m of matches) {
    const i = m ? text.indexOf(m, from) : -1;
    if (i < 0) continue;
    out += esc(text.slice(from, i)) + `<mark>${esc(m)}</mark>`;
    from = i + m.length;
  }
  return out + esc(text.slice(from));
}

export function redactResult(o: RedactOut) {
  const cats = new Map<string, number>();
  for (const f of o.findings) cats.set(f.category, (cats.get(f.category) ?? 0) + 1);
  const n = o.findings.length;
  const marked = o.mode === "redact" ? esc(o.output).replace(PLACEHOLDER, (m) => `<mark>${m}</mark>`) : markMatches(o.output, [...o.findings].sort((a, b) => a.start - b.start).map((f) => f.match));
  const verb = o.mode === "redact" ? "redacted" : o.mode === "block" ? "found: the send is refused" : "flagged";
  return `<p class="rd-sum${o.blocked ? " blocked" : ""}">${
    n
      ? `<b>${n}</b> ${n === 1 ? "secret" : "secrets"} ${verb} ${[...cats].map(([c, k]) => `<span class="rd-cat">${esc(c)}${k > 1 ? ` ×${k}` : ""}</span>`).join("")}`
      : `<b>0</b> secrets <span class="rd-cat ok">nothing to redact</span>`
  }</p>
<pre class="rd-out" tabindex="0">${marked}</pre>
${o.findings.length ? `<ol class="rd-list">${o.findings.map((f) => `<li><code>${f.line ?? "?"}:${f.column ?? "?"}</code><b>${esc(f.category)}</b><span>${esc(f.redacted)}</span></li>`).join("")}</ol>` : ""}`;
}

/* ---------- 5. TOON: internal/robot toon.go and internal/tokens ---------- */

export function toonResult(o: ToonOut) {
  const saved = o.json_tokens ? Math.round((1 - o.toon_tokens / o.json_tokens) * 100) : 0;
  const w = (n: number) => `${o.json_tokens ? Math.max(2, (n / Math.max(o.json_tokens, o.toon_tokens)) * 100) : 0}%`;
  return `<div class="tn-meter"><p class="tn-save"><b>${saved}%</b> fewer tokens</p>
<div class="tn-row"><span>JSON</span><span class="tn-bar json"><i style="width:${w(o.json_tokens)}"></i></span><b>${o.json_tokens}</b></div>
<div class="tn-row"><span>TOON</span><span class="tn-bar toon"><i style="width:${w(o.toon_tokens)}"></i></span><b>${o.toon_tokens}</b></div></div>
<pre class="tn-out" tabindex="0">${esc(o.toon)}</pre>`;
}

/* ---------- 6. Reservations: internal/reservationpath and the coordinator's deadlock detector ---------- */

export function overlapResult(o: OverlapOut, want?: boolean) {
  return `<p class="ov-big ${o.may_overlap ? "v-approve" : "v-allow"}"><i aria-hidden="true"></i>${o.may_overlap ? "Can collide" : "Never collide"}</p>
<p class="ov-why">${o.may_overlap ? "A file path can match both patterns, so exclusive reservations on them conflict." : "No file path can match both patterns, so two agents can hold them at once."}${
    want === undefined ? "" : ` <span class="ov-test">${want === o.may_overlap ? "Agrees with" : "Differs from"} <code>TestMayOverlap</code></span>`
  }</p>`;
}

/** The waits: who waits for whom, and on which file. A visitor releases one by clicking it. */
export function deadInput(input: DeadIn, out: DeadOut) {
  const inCycle = new Set<string>();
  for (const c of out.cycles) for (let i = 0; i < c.participants.length; i++) inCycle.add(`${c.participants[i]}>${c.participants[(i + 1) % c.participants.length]}`);
  const names = [...new Set(input.edges.flatMap((e) => [e.waiter, e.holder]))];
  const R = 66;
  const angle = (n: string) => -Math.PI / 2 + (names.indexOf(n) * 2 * Math.PI) / Math.max(names.length, 1);
  const at = (n: string) => [140 + R * Math.cos(angle(n)), 100 + R * Math.sin(angle(n))] as const;
  const arrows = input.edges
    .map((e) => {
      const [x1, y1] = at(e.waiter);
      const [x2, y2] = at(e.holder);
      const dx = x2 - x1;
      const dy = y2 - y1;
      const len = Math.hypot(dx, dy) || 1;
      const s = 17 / len;
      const t = 21 / len;
      return `<line class="${inCycle.has(`${e.waiter}>${e.holder}`) ? "cyc" : ""}" x1="${(x1 + dx * s).toFixed(1)}" y1="${(y1 + dy * s).toFixed(1)}" x2="${(x2 - dx * t).toFixed(1)}" y2="${(y2 - dy * t).toFixed(1)}" marker-end="url(#dl-${inCycle.has(`${e.waiter}>${e.holder}`) ? "r" : "g"})"/>`;
    })
    .join("");
  // Each name sits outside its node, away from the ring's centre, so no arrow runs through it.
  const nodes = names
    .map((n) => {
      const [x, y] = at(n);
      const a = angle(n);
      const c = Math.cos(a);
      const lx = x + c * 22;
      const ly = y + Math.sin(a) * 24 + 3.5;
      const anchor = c > 0.3 ? "start" : c < -0.3 ? "end" : "middle";
      const hot = [...inCycle].some((k) => k.startsWith(`${n}>`));
      return `<g class="${hot ? "hot" : ""}"><circle cx="${x.toFixed(1)}" cy="${y.toFixed(1)}" r="15"/><text x="${lx.toFixed(1)}" y="${ly.toFixed(1)}" text-anchor="${anchor}">${esc(n)}</text></g>`;
    })
    .join("");
  return `<svg class="dl-art" viewBox="0 0 280 200" role="img" aria-label="Who waits for whom"><defs><marker id="dl-g" viewBox="0 0 8 8" refX="7" refY="4" markerWidth="7" markerHeight="7" orient="auto"><path d="M0 0 8 4 0 8z"/></marker><marker id="dl-r" viewBox="0 0 8 8" refX="7" refY="4" markerWidth="7" markerHeight="7" orient="auto"><path d="M0 0 8 4 0 8z"/></marker></defs>${arrows}${nodes}</svg>
<ul class="dl-waits">${input.edges
    .map(
      (e, i) =>
        `<li><button type="button" class="dl-wait${inCycle.has(`${e.waiter}>${e.holder}`) ? " cyc" : ""}" data-edge="${i}" title="Release this wait"><span><b>${esc(e.waiter)}</b> waits for <b>${esc(e.holder)}</b></span><code>${esc(e.resource ?? "")}</code></button></li>`,
    )
    .join("")}</ul>`;
}

export function deadResult(o: DeadOut) {
  if (!o.cycles.length)
    return `<p class="ov-big v-allow"><i aria-hidden="true"></i>No deadlock</p><p class="ov-why">${o.edge_count} ${o.edge_count === 1 ? "wait" : "waits"} between ${o.node_count} agents, and every chain ends at an agent that isn’t waiting.</p>`;
  return `<p class="ov-big v-block"><i aria-hidden="true"></i>${o.cycles.length === 1 ? "Deadlock" : `${o.cycles.length} deadlocks`}</p>${o.cycles
    .map(
      (c) =>
        `<p class="ov-why"><b>${c.participants.map(esc).join(" → ")} → ${esc(c.participants[0]!)}</b> each wait on the next, over ${(c.resources ?? []).map((r) => `<code>${esc(r)}</code>`).join(", ")}.</p>${c.suggestion ? `<p class="dl-fix"><span class="micro">NTM suggests</span>${esc(c.suggestion)}</p>` : ""}`,
    )
    .join("")}`;
}
