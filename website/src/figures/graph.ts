import { $, calm, embedded, engine, esc, onVisible, put, putText, type Engine } from "./lib";
import * as W from "./_work-run";
import { liveLinks, marks, same } from "./_live";

/**
 * `ntm assign --watch` over two epics from NTM's own tracker. Each round is one call to NTM's Go (engine handOut):
 * worksource decides which beads may go out, the allocation planner picks a pane for each, and the files each pick
 * reserves come back with it. The build printed the whole default run (src/chapters/assign.ts); with the engine up,
 * every round is asked again in this tab and checked against the printed one. Approving the gated bead takes the run
 * somewhere the build never went, and from then on every answer is the browser's alone.
 */
export interface Work {
  sc: W.Scenario;
  rounds: W.Round[];
  /** The planner's weights, read from allocationTotalScore in internal/assign/allocation.go. */
  weights: [key: string, label: string, weight: number][];
}

/* ---------- Views, shared with the build ---------- */

const short = (id: string) => id.replace(/^bd-/, "").replace(/^hh0ac\./, "");
const tidy = (t: string) => t.replace(/^(Task|Sub-epic|EPIC):\s*/i, "");
function wrap(text: string, max: number): [string, string] {
  const words = text.split(" ");
  let a = "";
  let i = 0;
  while (i < words.length && (a + (a ? " " : "") + words[i]).length <= max) a += (a ? " " : "") + words[i++];
  let b = words.slice(i).join(" ");
  if (b.length > max) b = `${b.slice(0, max - 1).trimEnd()}…`;
  return [a || text.slice(0, max), b];
}
const colour = (sc: W.Scenario, pane: string, agent: Record<string, string>) => agent[sc.panes.find((p) => p.id === pane)?.agent_type ?? ""] ?? "#cdd6f4";

type NodeState = "done" | "work" | "ready" | "gated" | "mutex" | "blocked";
function nodeState(s: W.State, r: W.Round | undefined, id: string): [NodeState, string] {
  const b = s.beads.find((x) => x.id === id)!;
  if (b.status === "closed") return ["done", `✓ ${s.bars.find((x) => x.bead === id)?.pane ?? "closed"}`];
  if (b.status === "in_progress") return ["work", b.assignee ?? ""];
  const held = r?.held.find((h) => h.id === id);
  if (held?.reasons.includes("operator_gated")) return ["gated", "human-gated"];
  if (held?.reasons.some((x) => x.startsWith("mutex"))) return ["mutex", (b.labels ?? []).find((l) => l.startsWith("mutex:")) ?? "mutex"];
  if (held?.reasons.includes("blocked")) return ["blocked", "waits"];
  return ["ready", "ready"];
}

interface Box {
  x: number;
  y: number;
  w: number;
  h: number;
}
/** Where each bead sits: the epics run left to right on a wide screen and top to bottom on a phone. */
function layout(sc: W.Scenario, narrow: boolean) {
  const at = new Map<string, Box>();
  const groups: (Box & { label: string })[] = [];
  const bands: { y: number; text: string }[] = [];
  const NH = 50;
  let H = 0;
  if (!narrow) {
    const col = (c: number) => 6 + c * 200;
    const NW = 158;
    let top = 0;
    for (const e of sc.epics) {
      bands.push({ y: top + 12, text: `${e.id} · ${tidy(e.title)}` });
      const y0 = top + 24;
      // [chain…, group, chain…]: each group is the beads that wait on the same ones, side by side.
      let c = 0;
      const rows = Math.max(...e.groups.map((g) => (g.length > 3 ? 2 : g.length)));
      const mid = y0 + ((rows - 1) * 58) / 2;
      for (const g of e.groups) {
        if (g.length === 1) {
          at.set(g[0]!, { x: col(c), y: mid, w: NW, h: NH });
          c++;
        } else if (g.length <= 3) {
          g.forEach((id, i) => at.set(id, { x: col(c), y: y0 + i * 58, w: NW, h: NH }));
          c++;
        } else {
          const per = Math.ceil(g.length / 2);
          g.forEach((id, i) => at.set(id, { x: col(c + (i % per)), y: y0 + Math.floor(i / per) * 58, w: NW, h: NH }));
          groups.push({ x: col(c) - 7, y: y0 - 7, w: per * 200 - 42 + 14, h: 58 + NH + 14, label: "" });
          c += per;
        }
      }
      top = y0 + (rows - 1) * 58 + NH + 26;
    }
    H = top - 18;
    return { W: 772, H, at, groups, bands };
  }
  const NW = 344;
  let top = 0;
  for (const e of sc.epics) {
    bands.push({ y: top + 12, text: `${e.id} · ${tidy(e.title)}` });
    let y = top + 22;
    for (const g of e.groups) {
      if (g.length === 1) {
        at.set(g[0]!, { x: 8, y, w: NW, h: NH });
        y += NH + 30;
      } else {
        g.forEach((id, i) => at.set(id, { x: 8 + (i % 2) * 176, y: y + Math.floor(i / 2) * 58, w: 168, h: NH }));
        const rows = Math.ceil(g.length / 2);
        groups.push({ x: 1, y: y - 7, w: 358, h: (rows - 1) * 58 + NH + 14, label: "" });
        y += (rows - 1) * 58 + NH + 30;
      }
    }
    top = y + 4;
  }
  H = top - 24;
  return { W: 360, H, at, groups, bands };
}

/** The dependency graph: every bead of both epics, coloured by what NTM's last answer says about it. */
export function graphSvg(sc: W.Scenario, s: W.State, r: W.Round | undefined, agent: Record<string, string>, narrow: boolean) {
  const L = layout(sc, narrow);
  const closed = (id: string) => s.beads.find((b) => b.id === id)?.status === "closed";
  let out = "";
  for (const g of L.groups) out += `<rect class="grp" x="${g.x}" y="${g.y}" width="${g.w}" height="${g.h}" rx="14"/>`;
  for (const b of L.bands) out += `<text class="band" x="${narrow ? 8 : 6}" y="${b.y}">${esc(narrow && b.text.length > 56 ? `${b.text.slice(0, 55).trimEnd()}…` : b.text)}</text>`;
  // Edges: a bead waits for each bead it depends on. A group of parallel beads is joined as one where the layout stacks them.
  const edges = new Set<string>();
  for (const e of sc.epics) {
    for (let i = 1; i < e.groups.length; i++) {
      const from = e.groups[i - 1]!;
      const to = e.groups[i]!;
      const fromBox = from.length > 1 && (narrow || from.length > 3) ? L.groups.find((g) => contains(g, L.at.get(from[0]!)!)) : undefined;
      const toBox = to.length > 1 && (narrow || to.length > 3) ? L.groups.find((g) => contains(g, L.at.get(to[0]!)!)) : undefined;
      const sources = fromBox ? [{ box: fromBox, done: from.every(closed) }] : from.map((id) => ({ box: L.at.get(id)!, done: closed(id) }));
      const targets = toBox ? [toBox] : to.map((id) => L.at.get(id)!);
      for (const src of sources)
        for (const t of targets) {
          const key = `${src.box.x},${src.box.y}>${t.x},${t.y}`;
          if (edges.has(key)) continue;
          edges.add(key);
          out += narrow
            ? `<path class="edge${src.done ? " done" : ""}" d="M${src.box.x + src.box.w / 2} ${src.box.y + src.box.h} C${src.box.x + src.box.w / 2} ${src.box.y + src.box.h + 16} ${t.x + t.w / 2} ${t.y - 16} ${t.x + t.w / 2} ${t.y}"/>`
            : `<path class="edge${src.done ? " done" : ""}" d="M${src.box.x + src.box.w} ${src.box.y + src.box.h / 2} C${src.box.x + src.box.w + 22} ${src.box.y + src.box.h / 2} ${t.x - 22} ${t.y + t.h / 2} ${t.x} ${t.y + t.h / 2}"/>`;
        }
    }
  }
  for (const [id, p] of L.at) {
    const b = s.beads.find((x) => x.id === id)!;
    const [state, tag] = nodeState(s, r, id);
    const c = state === "work" ? colour(sc, b.assignee!, agent) : state === "done" ? colour(sc, tag.slice(2), agent) : "";
    const [l1, l2] = wrap(tidy(b.title), Math.floor((p.w - 20) / 6.3));
    out += `<g class="nd s-${state}"${c ? ` style="--agent:${c}"` : ""}><title>${esc(`${id} · ${b.title}`)}</title><rect x="${p.x}" y="${p.y}" width="${p.w}" height="${p.h}" rx="10"/><text class="id" x="${p.x + 10}" y="${p.y + 15}">${esc(id)}</text><text class="tg" x="${p.x + p.w - 10}" y="${p.y + 15}" text-anchor="end">${esc(tag)}</text><text class="tt" x="${p.x + 10}" y="${p.y + 30}">${esc(l1)}</text>${l2 ? `<text class="tt" x="${p.x + 10}" y="${p.y + 43}">${esc(l2)}</text>` : ""}</g>`;
  }
  return { viewBox: `0 0 ${L.W} ${L.H}`, inner: out };
}
const contains = (g: Box, b: Box) => b.x >= g.x && b.y >= g.y && b.x + b.w <= g.x + g.w + 1 && b.y + b.h <= g.y + g.h + 1;

/** One lane per pane: which bead it worked on, from when to when, up to now. */
export function lanesSvg(sc: W.Scenario, s: W.State, agent: Record<string, string>, end: number, narrow: boolean) {
  const Wd = narrow ? 360 : 760;
  const left = narrow ? 44 : 52;
  const lane = 26;
  const top = 18;
  const span = Math.max(end, s.clock + 5);
  const x = (m: number) => left + (m / span) * (Wd - left - 8);
  let out = "";
  const step = narrow ? 30 : 15;
  for (let m = 0; m <= span; m += step)
    out += `<line class="grid" x1="${x(m)}" x2="${x(m)}" y1="${top - 4}" y2="${top + lane * sc.panes.length}"/><text class="tick" x="${x(m)}" y="${top - 7}" text-anchor="middle">${W.hhmm(sc, m)}</text>`;
  sc.panes.forEach((p, i) => {
    const y = top + i * lane;
    out += `<text class="who" x="${left - 8}" y="${y + lane / 2 + 4}" text-anchor="end">${esc(p.id)}</text>`;
  });
  for (const bar of s.bars) {
    const i = sc.panes.findIndex((p) => p.id === bar.pane);
    const y = top + i * lane + 4;
    const x1 = x(bar.from);
    const x2 = x(bar.to ?? s.clock);
    const w = Math.max(3, x2 - x1 - 2);
    out += `<g class="bar${bar.to === undefined ? " now" : ""}" style="--agent:${colour(sc, bar.pane, agent)}"><title>${esc(`${bar.pane}: ${bar.bead}, ${W.hhmm(sc, bar.from)}–${bar.to === undefined ? "now" : W.hhmm(sc, bar.to)}`)}</title><rect x="${x1 + 1}" y="${y}" width="${w}" height="${lane - 8}" rx="5"/>${w > 30 ? `<text x="${x1 + 7}" y="${y + lane / 2}">${esc(short(bar.bead))}</text>` : ""}</g>`;
  }
  out += `<line class="clock" x1="${x(s.clock)}" x2="${x(s.clock)}" y1="${top - 4}" y2="${top + lane * sc.panes.length + 2}"/>`;
  return { viewBox: `0 0 ${Wd} ${top + lane * sc.panes.length + 6}`, inner: out };
}

const REASON: Record<string, string> = {
  operator_gated: "labelled human-gated: waits for a person",
  mutex_held: "its mutex group is held by work in progress",
  mutex_conflict: "its mutex group went to another bead this round",
};

/** What NTM answered this round: the picks, each with the planner's score taken apart, and what it held back and why. */
export function roundView(w: Work, s: W.State, r: W.Round, n: number) {
  const title = new Map(s.beads.map((b) => [b.id, tidy(b.title)]));
  const held = r.held.filter((h) => !h.reasons.includes("container") && !h.reasons.includes("lifecycle_not_open") && !h.reasons.includes("assigned"));
  const done = s.beads.filter((b) => b.issue_type !== "epic" && b.status === "closed").length;
  const total = s.beads.filter((b) => b.issue_type !== "epic").length;
  const closed = r.closed.length
    ? `<p class="wr-closed">${r.closed.map(([p, b]) => `<span><b>${esc(p)}</b> closed <code>${esc(b)}</code></span>`).join("")}</p>`
    : r.approved
      ? `<p class="wr-closed"><span>A person took <code>human-gated</code> off the gated bead.</span></p>`
      : n === 0
        ? `<p class="wr-closed"><span>Four idle panes, nothing claimed yet.</span></p>`
        : "";
  const picks = r.picks.length
    ? `<ol class="wr-picks">${r.picks
        .map((p) => {
          const segs = w.weights
            .map(([k, label, wt], i) => {
              const v = p.parts[i] ?? 0;
              return v * wt > 0.0005 ? `<i class="sg sg-${k}" style="width:${((v * wt) / 1) * 100}%" title="${esc(`${label}: ${v.toFixed(2)} × ${wt}`)}"></i>` : "";
            })
            .join("");
          const shown = p.paths.find((x) => /^(internal|cmd|tests|docs)\//.test(x)) ?? p.paths[0];
          const res = [
            ...(p.unblocks ? [`unblocks <b>${p.unblocks}</b>`] : []),
            ...(shown ? [`reserves <code>${esc(shown)}</code>${p.paths.length > 1 ? ` <span title="${esc(p.paths.join("  "))}">+${p.paths.length - 1} more</span>` : ""}`] : []),
          ];
          return `<li><p class="wr-pick"><b>${esc(p.pane)}</b><span class="arr" aria-hidden="true">←</span><code>${esc(p.bead)}</code><span class="wr-t">${esc(title.get(p.bead) ?? "")}</span><em>${p.score.toFixed(2)}</em></p><p class="wr-stack" role="img" aria-label="${esc(`Score ${p.score.toFixed(2)}: ${w.weights.map(([, l], i) => `${l} ${(p.parts[i] ?? 0).toFixed(2)}`).join(", ")}`)}">${segs}</p>${res.length ? `<p class="wr-res">${res.join(" · ")}</p>` : ""}</li>`;
        })
        .join("")}</ol>`
    : `<p class="wr-none">${r.eligible.length ? "Every pane is busy; the ready work waits for the next one to finish." : held.length ? "Nothing new can go out: what is left is waiting." : "No open work left."}</p>`;
  // Gated and mutex holds one by one; beads that only wait for others, grouped by what they wait for.
  const lines: string[] = [];
  const waiting = new Map<string, string[]>();
  for (const h of held) {
    const why = h.reasons.filter((x) => x !== "blocked");
    if (why.length) lines.push(`<li><span class="ids"><code>${esc(h.id)}</code></span><span>${esc(why.map((x) => REASON[x] ?? x).join("; "))}</span></li>`);
    else if (h.blocked_by?.length) {
      const key = h.blocked_by.join(", ");
      waiting.set(key, [...(waiting.get(key) ?? []), h.id]);
    }
  }
  for (const [on, ids] of waiting)
    lines.push(`<li><span class="ids">${ids.map((id) => `<code>${esc(ids.length > 2 ? short(id) : id)}</code>`).join("")}</span><span>${ids.length === 1 ? "waits" : "wait"} for ${esc(on)}</span></li>`);
  const holds = lines.length ? `<ul class="wr-held">${lines.join("")}</ul>` : "";
  return `<p class="wr-head"><span class="micro">Round ${n} · ${W.hhmm(w.sc, r.at)}</span><span class="wr-count"><b>${r.picks.length}</b> handed out · <b>${r.eligible.length}</b> ready · <b>${done}</b>/${total} closed</span></p>${closed}${picks}${holds ? `<p class="micro wr-sub">Held back</p>${holds}` : ""}`;
}

export function historyItem(sc: W.Scenario, r: W.Round) {
  const what = [
    ...r.closed.map(([p, b]) => `<span class="h-close"><b>${esc(p)}</b> ✓ ${esc(short(b))}</span>`),
    ...(r.approved ? [`<span class="h-ok">gate cleared</span>`] : []),
    ...r.picks.map((p) => `<span class="h-pick"><b>${esc(p.pane)}</b> ← ${esc(short(p.bead))}</span>`),
  ];
  return `<li><time>${W.hhmm(sc, r.at)}</time>${what.join("") || `<span class="h-none">no change</span>`}</li>`;
}

export const scoreKey = (w: Work) =>
  `<ul class="wr-key">${w.weights.map(([k, label, wt]) => `<li><i class="sg sg-${k}"></i>${esc(label)} <span>×${wt}</span></li>`).join("")}</ul>`;

/* ---------- The page ---------- */

export default function mount(root: HTMLElement) {
  const w = embedded<Work>(root, "work");
  const agent = embedded<Record<string, string>>(root, "colours");
  const sc = w.sc;
  const end = w.rounds.at(-1)!.at;
  // The build prints each chart twice, laid out wide and narrow, and CSS shows the one that fits the figure's
  // width; the page redraws only the one on show.
  const shown = (chart: "graph" | "lanes") => {
    // The layout off show is emptied, so the figure holds one copy of each chart.
    const off = $<SVGSVGElement>(`.wg-${chart}[data-layout="${narrow ? "wide" : "narrow"}"]`, root);
    if (off.firstChild) off.replaceChildren();
    return $<SVGSVGElement>(`.wg-${chart}[data-layout="${narrow ? "narrow" : "wide"}"]`, root);
  };
  const panel = $("[data-round]", root);
  const events = $("[data-events]", root);
  const clock = $("[data-clock]", root);
  const m = marks(root);
  const play = $<HTMLButtonElement>('[data-act="play"]', root);
  const approve = $<HTMLButtonElement>('[data-act="approve"]', root);
  const wrapEl = $(".wg", root);

  let s: W.State;
  let rounds: W.Round[];
  let finished = false;
  let deviated = false;
  let busy = false;
  let playing = false;
  let timer = 0;
  let narrow = wrapEl.clientWidth < 600;
  let eng: Engine | undefined;
  const live = engine().then(
    (e) => (eng = e),
    (err) => {
      console.error(err);
      return undefined;
    },
  );

  function reset() {
    s = W.fresh(sc);
    rounds = [w.rounds[0]!];
    W.claim(sc, s, w.rounds[0]!);
    finished = false;
    deviated = false;
  }

  // Mounting and the engine's check of the first round each draw what the build printed: only what differs is written.
  function draw() {
    const r = rounds.at(-1)!;
    const g = graphSvg(sc, s, r, agent, narrow);
    const graph = shown("graph");
    if (graph.getAttribute("viewBox") !== g.viewBox) graph.setAttribute("viewBox", g.viewBox);
    put(graph, g.inner);
    const l = lanesSvg(sc, s, agent, end, narrow);
    const lanes = shown("lanes");
    if (lanes.getAttribute("viewBox") !== l.viewBox) lanes.setAttribute("viewBox", l.viewBox);
    put(lanes, l.inner);
    put(panel, roundView(w, s, r, rounds.length - 1));
    put(
      events,
      rounds
        .slice(-8)
        .reverse()
        .map((x) => historyItem(sc, x))
        .join(""),
    );
    putText(clock, W.hhmm(sc, s.clock));
    const gated = s.beads.some((b) => (b.labels ?? []).some((l) => sc.gates.includes(l)) && b.status !== "closed");
    approve.disabled = !gated || !eng;
    play.toggleAttribute("data-done", finished);
  }

  function mark(ms: number | undefined, state: "match" | "differ" | "yours" | "build") {
    m.time(ms);
    m.parity(state, state === "yours" ? "Your run, answered live" : undefined);
  }

  /** One round: NTM's answer for the panes as they are now, claimed. */
  async function round(closed: W.Round["closed"], approved = false) {
    const n = rounds.length;
    let r: W.Round | undefined;
    let ms: number | undefined;
    if (eng) {
      try {
        const [out, t] = await eng.timed.handOut(W.request(sc, s));
        r = W.summarize(out, s.clock, closed, approved || undefined);
        ms = t;
      } catch (err) {
        console.error(err);
      }
    }
    const printed = deviated ? undefined : w.rounds[n];
    r ??= printed;
    if (!r) return false;
    W.claim(sc, s, r);
    rounds.push(r);
    mark(ms, ms === undefined ? "build" : deviated ? "yours" : same(r, printed) ? "match" : "differ");
    return true;
  }

  async function step() {
    if (busy || finished) return;
    busy = true;
    const closed = W.advance(sc, s);
    if (!closed) finished = true;
    else if (!(await round(closed))) finished = true;
    busy = false;
    draw();
    if (finished) stop();
  }

  function stop() {
    clearTimeout(timer);
    playing = false;
    play.setAttribute("aria-pressed", "false");
    wrapEl.removeAttribute("data-playing");
  }
  function tick() {
    if (!playing) return;
    void step().then(() => {
      if (playing && !finished) timer = window.setTimeout(tick, calm ? 1800 : 1100);
    });
  }

  root.addEventListener("click", (e) => {
    const b = (e.target as Element).closest<HTMLButtonElement>("[data-act]");
    if (!b) return;
    const act = b.dataset.act;
    if (act === "play") {
      if (playing) stop();
      else if (!finished) {
        playing = true;
        play.setAttribute("aria-pressed", "true");
        wrapEl.setAttribute("data-playing", "");
        tick();
      }
    } else if (act === "step") {
      stop();
      void step();
    } else if (act === "reset") {
      stop();
      reset();
      mark(undefined, "build");
      draw();
      void verifyFirst();
    } else if (act === "approve" && eng && !busy) {
      W.approve(sc, s);
      deviated = true;
      finished = false;
      busy = true;
      void round([], true).then(() => {
        busy = false;
        draw();
      });
    }
  });

  /** The first round again, asked of the engine from the same empty start, to check the printed answer. */
  async function verifyFirst() {
    const e = await live;
    if (!e || rounds.length !== 1) return;
    try {
      const [out, ms] = await e.timed.handOut(W.request(sc, W.fresh(sc)));
      if (rounds.length !== 1) return;
      mark(ms, same(W.summarize(out, 0, []), w.rounds[0]) ? "match" : "differ");
      root.dataset.live = "";
    } catch (err) {
      console.error(err);
    }
    draw();
  }

  liveLinks(root);

  onVisible(root, (v) => {
    if (!v && playing) stop();
  });
  new ResizeObserver(() => {
    const n = wrapEl.clientWidth < 600;
    if (n !== narrow) {
      narrow = n;
      draw();
    }
  }).observe(wrapEl);

  reset();
  draw();
  void verifyFirst();
}
