import { $, calm, esc, onVisible } from "./lib";

/**
 * Dependency-strategy assignment over a small Beads graph. The rules follow NTM's: rank ready work
 * by how much it unblocks, never dispatch epics or gated labels, and hold back a task whose mutex:
 * group is already in progress. The graph and timings are made up for the example.
 */
interface Bead {
  id: string;
  t: string;
  deps: string[];
  col: number;
  row: number;
  len: number;
  epic?: boolean;
  gate?: string;
  mutex?: string;
}
const BEADS: Bead[] = [
  { id: "bd-1a7", t: "Payouts schema", deps: [], col: 0, row: 0, len: 3 },
  { id: "bd-2k4", t: "Auth middleware", deps: [], col: 0, row: 1, len: 4 },
  { id: "bd-3c9", t: "Pick a payments vendor", deps: [], col: 0, row: 2, len: 2, gate: "human-gated" },
  { id: "bd-4x0", t: "Epic: Payouts v2", deps: [], col: 0, row: 3, len: 0, epic: true },
  { id: "bd-5e2", t: "Payout handlers", deps: ["bd-1a7", "bd-2k4"], col: 1, row: 0, len: 5 },
  { id: "bd-6f1", t: "Payouts migration", deps: ["bd-1a7"], col: 1, row: 1, len: 3, mutex: "db" },
  { id: "bd-7g8", t: "Ledger index", deps: [], col: 1, row: 2, len: 3, mutex: "db" },
  { id: "bd-8h3", t: "Vendor SDK wrapper", deps: ["bd-3c9"], col: 1, row: 3, len: 3 },
  { id: "bd-9i5", t: "Payout webhooks", deps: ["bd-5e2", "bd-8h3"], col: 2, row: 0, len: 4 },
  { id: "bd-10j", t: "Admin screens", deps: ["bd-5e2"], col: 2, row: 1, len: 4 },
  { id: "bd-11k", t: "Load test", deps: ["bd-5e2", "bd-6f1"], col: 2, row: 2, len: 3 },
  { id: "bd-12m", t: "Release notes", deps: ["bd-9i5", "bd-10j", "bd-11k"], col: 3, row: 1, len: 2 },
];
const AGENTS = [
  { pane: "cc_1", name: "BlueLake", colour: "#cba6f7" },
  { pane: "cc_2", name: "GreenCastle", colour: "#cba6f7" },
  { pane: "cod_1", name: "RedStone", colour: "#89b4fa" },
];

interface State {
  closed: Set<string>;
  working: Map<string, { agent: number; left: number }>;
  approved: boolean;
  events: string[];
  noted: Set<string>;
  tick: number;
}
const fresh = (): State => ({ closed: new Set(), working: new Map(), approved: false, events: [], noted: new Set(), tick: 0 });

const byId = new Map(BEADS.map((b) => [b.id, b]));
function unblocks(id: string, closed: Set<string>, seen = new Set<string>()): number {
  for (const b of BEADS) if (b.deps.includes(id) && !closed.has(b.id) && !seen.has(b.id)) {
    seen.add(b.id);
    unblocks(b.id, closed, seen);
  }
  return seen.size;
}
const ready = (b: Bead, s: State) => !s.closed.has(b.id) && !s.working.has(b.id) && b.deps.every((d) => s.closed.has(d));

function assignIdle(s: State) {
  for (let a = 0; a < AGENTS.length; a++) {
    if ([...s.working.values()].some((w) => w.agent === a)) continue;
    const candidates = BEADS.filter((b) => ready(b, s)).sort((x, y) => unblocks(y.id, s.closed) - unblocks(x.id, s.closed) || x.col - y.col || x.row - y.row);
    let chosen: Bead | undefined;
    for (const b of candidates) {
      if (b.epic) {
        if (!s.noted.has(b.id)) s.events.unshift(`<b>${b.id}</b> skipped: epics are never sent to a worker.`), s.noted.add(b.id);
        continue;
      }
      if (b.gate && !s.approved) {
        if (!s.noted.has(b.id)) s.events.unshift(`<b>${b.id}</b> skipped: labelled <code>${b.gate}</code>, so it waits for a person.`), s.noted.add(b.id);
        continue;
      }
      if (b.mutex && [...s.working.keys()].some((w) => byId.get(w)!.mutex === b.mutex)) {
        const key = `${b.id}:mutex:${s.tick}`;
        if (!s.noted.has(`${b.id}:mutex`)) s.events.unshift(`<b>${b.id}</b> held back: <code>mutex:${b.mutex}</code> is already in progress.`), s.noted.add(`${b.id}:mutex`), s.noted.add(key);
        continue;
      }
      chosen = b;
      break;
    }
    if (!chosen) continue;
    s.working.set(chosen.id, { agent: a, left: chosen.len });
    const u = unblocks(chosen.id, s.closed);
    s.events.unshift(`<span class="who" style="--agent:${AGENTS[a]!.colour}">${AGENTS[a]!.pane}</span> claimed <b>${chosen.id}</b> ${esc(chosen.t)}${u ? `, which unblocks ${u}` : ""}.`);
  }
}

function step(s: State) {
  s.tick++;
  for (const [id, w] of [...s.working]) {
    w.left--;
    if (w.left <= 0) {
      s.working.delete(id);
      s.closed.add(id);
      s.events.unshift(`<span class="who" style="--agent:${AGENTS[w.agent]!.colour}">${AGENTS[w.agent]!.pane}</span> closed <b>${id}</b>; NTM released its reservations.`);
    }
  }
  assignIdle(s);
  s.events = s.events.slice(0, 7);
}
const finished = (s: State) => BEADS.every((b) => b.epic || s.closed.has(b.id));

export default function mount(root: HTMLElement) {
  const svg = $<SVGSVGElement>(".graph-art", root);
  const agentsEl = $("[data-agents]", root);
  const eventsEl = $("[data-events]", root);
  const play = $<HTMLButtonElement>('[data-act="play"]', root);
  const approve = $<HTMLButtonElement>('[data-act="approve"]', root);
  let s = fresh();
  assignIdle(s);
  let timer = 0;
  let playing = false;
  let narrow = false;

  function pos(b: Bead) {
    if (!narrow) return { x: 14 + b.col * 188, y: 22 + b.row * 84, w: 162, h: 46 };
    // Depth runs down the page on a phone: two tasks per row inside each depth band.
    const bandRows = [2, 2, 2, 1];
    let top = 14;
    for (let c = 0; c < b.col; c++) top += bandRows[c]! * 64 + 26;
    return { x: 8 + (b.row % 2) * 176, y: top + Math.floor(b.row / 2) * 64, w: 168, h: 48 };
  }

  function draw() {
    const W = narrow ? 360 : 760;
    const H = narrow ? 14 + 7 * 64 + 3 * 26 + 10 : 360;
    svg.setAttribute("viewBox", `0 0 ${W} ${H}`);
    let out = "";
    for (const b of BEADS) {
      const p = pos(b);
      for (const d of b.deps) {
        const q = pos(byId.get(d)!);
        const done = s.closed.has(d);
        out += narrow
          ? `<path class="edge${done ? " done" : ""}" d="M${q.x + q.w / 2} ${q.y + q.h} C${q.x + q.w / 2} ${q.y + q.h + 22} ${p.x + p.w / 2} ${p.y - 22} ${p.x + p.w / 2} ${p.y}"/>`
          : `<path class="edge${done ? " done" : ""}" d="M${q.x + q.w} ${q.y + q.h / 2} C${q.x + q.w + 26} ${q.y + q.h / 2} ${p.x - 26} ${p.y + p.h / 2} ${p.x} ${p.y + p.h / 2}"/>`;
      }
    }
    for (const b of BEADS) {
      const p = pos(b);
      const w = s.working.get(b.id);
      const cls = s.closed.has(b.id) ? "done" : w ? "work" : b.epic ? "epic" : b.gate && !s.approved ? "gated" : ready(b, s) ? "ready" : "blocked";
      const colour = w ? AGENTS[w.agent]!.colour : "";
      const tag = w ? AGENTS[w.agent]!.pane : s.closed.has(b.id) ? "closed" : b.epic ? "epic" : b.gate && !s.approved ? b.gate : b.mutex ? `mutex:${b.mutex}` : "";
      out += `<g class="node ${cls}"${colour ? ` style="--agent:${colour}"` : ""}><rect x="${p.x}" y="${p.y}" width="${p.w}" height="${p.h}" rx="10"/><text class="id" x="${p.x + 10}" y="${p.y + 17}">${b.id}</text>${tag ? `<text class="tag" x="${p.x + p.w - 10}" y="${p.y + 17}" text-anchor="end">${esc(tag)}</text>` : ""}<text class="label" x="${p.x + 10}" y="${p.y + 35}">${esc(b.t)}</text></g>`;
    }
    svg.innerHTML = out;
    agentsEl.innerHTML = AGENTS.map((a, i) => {
      const cur = [...s.working].find(([, w]) => w.agent === i);
      return `<li style="--agent:${a.colour}"><i></i><b>${a.pane}</b><span>[${a.name}]</span><em>${cur ? `${cur[0]} · ${esc(byId.get(cur[0])!.t)}` : finished(s) ? "done" : "idle"}</em></li>`;
    }).join("");
    eventsEl.innerHTML = s.events.map((e) => `<li>${e}</li>`).join("");
    approve.disabled = s.approved;
    if (finished(s)) stop();
  }

  function stop() {
    clearInterval(timer);
    playing = false;
    play.setAttribute("aria-pressed", "false");
    play.toggleAttribute("data-done", finished(s));
  }
  function start() {
    if (finished(s)) return;
    playing = true;
    play.setAttribute("aria-pressed", "true");
    play.removeAttribute("data-done");
    clearInterval(timer);
    timer = window.setInterval(() => {
      step(s);
      draw();
    }, calm ? 1500 : 900);
  }

  root.addEventListener("click", (e) => {
    const b = (e.target as Element).closest<HTMLButtonElement>("[data-act]");
    if (!b) return;
    const act = b.dataset.act;
    if (act === "play") playing ? stop() : start();
    else if (act === "step") {
      stop();
      step(s);
      draw();
    } else if (act === "reset") {
      stop();
      s = fresh();
      assignIdle(s);
      play.removeAttribute("data-done");
      draw();
    } else if (act === "approve") {
      s.approved = true;
      s.events.unshift("A person removed <code>human-gated</code> from <b>bd-3c9</b>; it can now be assigned.");
      assignIdle(s);
      draw();
    }
  });
  onVisible(root, (v) => {
    if (!v && playing) stop();
  });
  const fit = () => {
    const n = root.querySelector(".graph-wrap")!.clientWidth < 600;
    if (n !== narrow) {
      narrow = n;
      draw();
    }
  };
  new ResizeObserver(fit).observe(root.querySelector(".graph-wrap")!);
  narrow = root.querySelector(".graph-wrap")!.clientWidth < 600;
  draw();
}
