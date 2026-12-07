/**
 * The hero's simulated session: a tmux window with one pane per agent. Pane titles
 * (`payments__cc_1`), Agent Mail badges, the states and the `--robot-terse` line follow
 * NTM's formats (internal/robot/robot_status.go TerseState.String); what the agents print
 * is illustrative. Shared by the build (a still first frame, so the hero is never empty)
 * and the page (the running simulation).
 */
import { esc } from "./lib";

export type AgentKey = "cc" | "cod" | "grok" | "omp";
export type PaneState = "working" | "idle" | "limited";

export const AGENTS: Record<AgentKey, { name: string; colour: string }> = {
  cc: { name: "Claude Code", colour: "#cba6f7" },
  cod: { name: "Codex", colour: "#89b4fa" },
  grok: { name: "Grok Build", colour: "#f5e0dc" },
  omp: { name: "Oh My Pi", colour: "#f5c2e7" },
};
export const ORDER: AgentKey[] = ["cc", "cod", "grok", "omp"];
export const MAX_PER_TYPE = 4;
export const MAX_PANES = 10;
export const SESSION = "api";

const NAMES = ["BlueLake", "GreenCastle", "RedStone", "AmberRiver", "SilverPond", "JadeCanyon", "CoralFox", "IvoryHawk", "WhiteMountain", "CopperGlen", "SlateHeron", "PineMeadow"];

export const TASKS: [id: string, title: string, file: string][] = [
  ["bd-3u9", "Retry webhook sends with backoff", "webhook/sender"],
  ["bd-26s", "Dry-run mode for refunds", "refunds/plan"],
  ["bd-3co", "Detect conflicts on restore", "ledger/restore"],
  ["bd-2aw", "Idempotency keys on /charges", "api/charges"],
  ["bd-41k", "Split invoice renderer", "billing/invoice"],
  ["bd-1qz", "Fix flaky settlement test", "settle/batch"],
  ["bd-4m7", "Rate-limit the payouts API", "api/payouts"],
  ["bd-0xe", "Migrate cards table to UUIDs", "store/cards"],
  ["bd-58c", "Trace IDs through the queue", "worker/queue"],
  ["bd-2r1", "Currency rounding audit", "money/round"],
  ["bd-3hp", "Expire stale auth sessions", "auth/session"],
  ["bd-1fb", "Backfill missing receipts", "receipts/backfill"],
  ["bd-47t", "Paginate the disputes list", "api/disputes"],
  ["bd-0v2", "Shrink the webhook payload", "webhook/encode"],
  ["bd-5aa", "Ledger close at month end", "ledger/close"],
  ["bd-2gd", "Reconcile bank statements", "bank/reconcile"],
];

/** What each harness prints while it works, roughly in its own style. Illustrative, not captured. */
const WORK: Record<AgentKey, (f: string) => string[]> = {
  cc: (f) => [`● Read(internal/${f}.go)`, `  └ Read 214 lines`, `● Update(internal/${f}.go)`, `  └ Updated with 9 additions and 3 removals`, `● Bash(go test ./internal/${f.split("/")[0]}/...)`, `  └ ok   internal/${f.split("/")[0]}  0.48s`, `* Thinking… (esc to interrupt)`],
  cod: (f) => [`• Explored`, `  └ Read ${f.split("/")[1]}.go`, `• Edited internal/${f}.go (+14 -2)`, `• Ran go test ./internal/${f.split("/")[0]}/...`, `  └ ok   0.51s`, `◦ Working (esc to interrupt)`],
  grok: (f) => [`▸ read internal/${f}.go`, `▸ plan: 3 edits, 1 new test`, `▸ edit ${f.split("/")[1]}.go`, `▸ run go vet ./...`, `  no issues`, `⠋ thinking`],
  omp: (f) => [`✓ read internal/${f}.go`, `✓ edit ${f.split("/")[1]}.go +7 −1`, `✓ bash go test ./internal/${f.split("/")[0]}`, `  PASS`, `⎋ Working…`],
};
const IDLE: Record<AgentKey, string[]> = {
  cc: ["Done. Tests pass and the change is committed.", "", "> "],
  cod: ["Finished. 1 file changed, tests green.", "", "› "],
  grok: ["Task complete.", "", "❯ "],
  omp: ["All steps finished.", "", "╭──────────╮", "╰──────────╯"],
};
const LIMITED: Record<AgentKey, string[]> = {
  cc: ["You've hit your limit · resets 4pm", "", "> "],
  cod: ["■ You've reached your usage limit.", "  Try again later."],
  grok: ["rate limit exceeded, retrying later"],
  omp: ["server_error: 429 Too Many Requests", "Dismissed when you send your next message."],
};

export interface Pane {
  type: AgentKey;
  n: number;
  name: string;
  state: PaneState;
  task?: number;
  lines: string[];
  step: number;
  /** Ticks left in the current state. */
  left: number;
  /** The bead the pane is working on, as the feed and the pane name it. */
  label?: string;
  ctx: number;
}

export interface Swarm {
  counts: Record<AgentKey, number>;
  panes: Pane[];
  next: number;
  done: number;
  blocked: number;
  tick: number;
  seed: number;
  /** What the session did, newest last: the activity feed beside the window. */
  log: FeedEvent[];
}

export type EventKind = "assign" | "done" | "limit" | "back";
export interface FeedEvent {
  tick: number;
  kind: EventKind;
  pane: string;
  task?: string;
}

function note(s: Swarm, kind: EventKind, p: Pane, task?: string) {
  s.log.push({ tick: s.tick, kind, pane: title(p), task });
  if (s.log.length > 8) s.log.splice(0, s.log.length - 8);
}

/** Beads closed before the window opens. None of them is in TASKS, so the feed never closes a task it assigns later. */
const EARLIER = ["bd-1kx", "bd-3zn", "bd-2pe"];

/** A small deterministic generator, so the first frame is the same in the build and in the page. */
export function rand(s: Swarm) {
  s.seed = (s.seed * 1664525 + 1013904223) >>> 0;
  return s.seed / 4294967296;
}

const title = (p: Pane) => `${SESSION}__${p.type}_${p.n}`;

function start(s: Swarm, p: Pane) {
  if (s.next >= TASKS.length + 6) {
    p.state = "idle";
    p.task = undefined;
    p.label = undefined;
    p.lines = IDLE[p.type].slice();
    p.left = 1e9;
    return;
  }
  // Once the list has been worked through, the next round is follow-up beads: children of the first ones.
  const round = Math.floor(s.next / TASKS.length);
  p.task = s.next++ % TASKS.length;
  const t = TASKS[p.task]!;
  p.label = round ? `${t[0]}.${round}` : t[0];
  note(s, "assign", p, p.label);
  p.state = "working";
  p.step = 0;
  p.lines = [`▶ ${p.label} ${round ? "Follow-up: " : ""}${t[1]}`];
  p.left = 7 + Math.floor(rand(s) * 9);
}

export function create(counts: Record<AgentKey, number>, seed = 7): Swarm {
  const s: Swarm = { counts: { ...counts }, panes: [], next: 0, done: 0, blocked: 4, tick: 0, seed, log: [] };
  layout(s);
  // A swarm already under way: most agents working, a couple between tasks.
  s.panes.forEach((p, i) => {
    if (i % 4 === 3) {
      p.state = "idle";
      p.lines = IDLE[p.type].slice();
      p.left = 2 + i;
    } else {
      start(s, p);
      const steps = 2 + Math.floor(rand(s) * 4);
      for (let k = 0; k < steps; k++) advance(s, p);
    }
    p.ctx = 18 + Math.floor(rand(s) * 50);
  });
  // The feed opens on the minutes before: the idle panes' last tasks closing, then the assignments, spaced out.
  const closed: FeedEvent[] = s.panes
    .filter((p) => p.state === "idle")
    .map((p, i) => ({ tick: 0, kind: "done", pane: title(p), task: EARLIER[i % EARLIER.length] }));
  s.log = [...s.log.slice(0, -2), ...closed, ...s.log.slice(-2)].slice(-8);
  s.log.forEach((e, i, all) => (e.tick = -(all.length - i) * 4 - Math.floor(rand(s) * 3)));
  return s;
}

/** Brings the panes in line with the counts, keeping the panes that remain. */
export function layout(s: Swarm) {
  const kept: Pane[] = [];
  let name = 0;
  const used = new Set(s.panes.map((p) => p.name));
  for (const type of ORDER) {
    for (let n = 1; n <= s.counts[type]; n++) {
      const old = s.panes.find((p) => p.type === type && p.n === n);
      if (old) {
        kept.push(old);
        continue;
      }
      while (used.has(NAMES[name % NAMES.length]!)) name++;
      const p: Pane = { type, n, name: NAMES[name % NAMES.length]!, state: "idle", lines: ["starting…"], step: 0, left: 2, ctx: 4 };
      used.add(p.name);
      kept.push(p);
    }
  }
  s.panes = kept;
}

function advance(s: Swarm, p: Pane) {
  const t = TASKS[p.task ?? 0]!;
  const script = WORK[p.type](t[2]);
  const line = script[p.step % script.length]!;
  p.step++;
  p.lines.push(line);
  if (p.lines.length > 9) p.lines.splice(1, p.lines.length - 9);
  p.ctx = Math.min(96, p.ctx + 1 + Math.floor(rand(s) * 3));
}

/** One step of the session. Returns nothing; read the swarm afterwards. */
export function step(s: Swarm) {
  s.tick++;
  const limited = s.panes.some((p) => p.state === "limited");
  for (const p of s.panes) {
    p.left--;
    if (p.state === "working") {
      advance(s, p);
      if (p.left <= 0) {
        s.done++;
        note(s, "done", p, p.label);
        if (s.blocked > 0 && rand(s) < 0.5) s.blocked--;
        p.state = "idle";
        p.lines = IDLE[p.type].slice();
        p.left = 2 + Math.floor(rand(s) * 3);
      } else if (!limited && (p.type === "cc" || p.type === "cod") && p.ctx > 55 && rand(s) < 0.012) {
        p.state = "limited";
        note(s, "limit", p);
        p.lines = LIMITED[p.type].slice();
        p.left = 9;
        p.task = undefined;
        p.label = undefined;
      }
    } else if (p.left <= 0) {
      if (p.state === "limited") {
        note(s, "back", p);
        p.state = "idle";
        p.lines = IDLE[p.type].slice();
        p.left = 1;
        p.ctx = 12;
      } else {
        start(s, p);
      }
    }
  }
}

export function tally(s: Swarm) {
  const working = s.panes.filter((p) => p.state === "working").length;
  const idle = s.panes.filter((p) => p.state === "idle").length;
  const limited = s.panes.filter((p) => p.state === "limited").length;
  const ready = Math.max(0, TASKS.length + 6 - s.next - s.blocked);
  const ctx = s.panes.length ? Math.round(s.panes.reduce((a, p) => a + p.ctx, 0) / s.panes.length) : 0;
  const terse = `S:${SESSION}|A:${s.panes.length - limited}/${s.panes.length}|W:${working}|I:${idle}|E:0|C:${ctx}%|B:R${ready}/I${working}/B${s.blocked}|M:0|^:0|!:${limited ? `${limited}w` : "0"}`;
  return { working, idle, limited, ready, done: s.done, terse };
}

export const command = (counts: Record<AgentKey, number>) =>
  `ntm spawn ${SESSION}${ORDER.filter((t) => counts[t] > 0)
    .map((t) => ` --${t}=${counts[t]}`)
    .join("")}`;

/** tmux's tiled layout, near enough: as square a grid as the panes allow, with the last row widened to fill. */
export function grid(n: number, maxCols = 4) {
  const cols = Math.min(maxCols, n <= 1 ? 1 : n <= 2 ? 2 : n <= 4 ? 2 : n <= 9 ? 3 : 4);
  const rows = Math.ceil(n / cols);
  return { cols, rows };
}

const LABEL: Record<PaneState, string> = { working: "working", idle: "idle", limited: "rate limited" };

export function paneHtml(p: Pane, span = 12) {
  const { task, log } = paneText(p);
  return `<div class="pane s-${p.state}" style="--agent:${AGENTS[p.type].colour};grid-column:span ${span}"><div class="pane-head"><span class="pane-title">${title(p)}</span><span class="badge">[${p.name}]</span>${stateHtml(p.state)}</div><div class="pane-body">${task !== undefined ? taskHtml(task) : ""}<div class="log">${log
    .map(lineHtml)
    .join("")}</div></div>${ctxHtml(p.ctx)}</div>`;
}

/** What a pane prints: the task line (while it works on one) and the log under it. The page patches a drawn pane from this. */
export function paneText(p: Pane) {
  const task = p.task !== undefined && p.state === "working" ? TASKS[p.task]! : undefined;
  // The task line stays at the top; the log under it keeps its newest lines in view, as a terminal does.
  return { task: task ? p.lines[0]! : undefined, log: task ? p.lines.slice(1) : p.lines };
}
export const stateHtml = (state: PaneState) => `<span class="state" title="${LABEL[state]}"><b>${LABEL[state]}</b></span>`;
export const taskHtml = (line: string) => `<p class="task">${esc(line)}</p>`;
export const lineHtml = (line: string) => `<p>${esc(line) || "&nbsp;"}</p>`;
export const ctxHtml = (ctx: number) => `<span class="ctx" style="--c:${ctx}%" title="Context used: ${ctx}%"></span>`;
/** The right end of the tmux status line. */
export const statusText = (s: Swarm) => `${tally(s).ready} ready · ${s.panes.length} panes`;

export function windowHtml(s: Swarm, maxCols = 4) {
  const { cols, rows } = grid(s.panes.length, maxCols);
  const n = s.panes.length;
  const rem = n % cols;
  // Twelve grid columns: a pane spans 12/cols, and the panes of a short last row widen to fill it, as tmux's tiled layout does.
  const panes = s.panes.map((p, i) => paneHtml(p, rem && i >= n - rem ? 12 / rem : 12 / cols)).join("");
  return `<div class="tmux"><div class="tmux-bar" aria-hidden="true"><span class="dots"><i></i><i></i><i></i></span><span class="tb-title">ssh dev · tmux attach -t ${SESSION}</span></div><div class="tmux-panes" style="--rows:${rows}">${panes}</div><div class="tmux-status"><span class="ts-left"><b>[${SESSION}]</b> 0:agents*</span><span class="ts-right">${statusText(s)}</span></div></div>`;
}

/** The first frame, rendered by the build so the hero has a picture before any script runs. */
export const DEFAULT_COUNTS: Record<AgentKey, number> = { cc: 3, cod: 2, grok: 1, omp: 1 };
export const swarmFallback = () => windowHtml(create(DEFAULT_COUNTS));

export const stepper = (type: AgentKey, label: string, value: number) =>
  `<div class="stepper" data-agent="${type}" style="--agent:${AGENTS[type].colour}"><span class="st-label"><i></i>${label}<small>--${type}</small></span><span class="st-ctl"><button type="button" data-d="-1" aria-label="One fewer ${label} agent">−</button><output aria-live="polite" aria-label="${label} agents">${value}</output><button type="button" data-d="1" aria-label="One more ${label} agent">+</button></span></div>`;

const clock = (tick: number) => {
  const t = 14 * 3600 + 6 * 60 + 10 + tick * 6;
  return [Math.floor(t / 3600) % 24, Math.floor(t / 60) % 60, t % 60].map((v) => String(v).padStart(2, "0")).join(":");
};
const EVENT: Record<EventKind, [label: string, say: (e: FeedEvent) => string]> = {
  assign: ["assign", (e) => `${e.task} → ${e.pane}`],
  done: ["closed", (e) => `${e.task} · ${e.pane}`],
  limit: ["rate limit", (e) => `${e.pane} · wait for reset`],
  back: ["resumed", (e) => `${e.pane} · quota back`],
};
/** The last few events, oldest first, as list items for the activity feed. */
export const feedHtml = (s: Swarm, n = 4) =>
  s.log
    .slice(-n)
    .map((e) => `<li class="ev-${e.kind}"><time>${clock(e.tick)}</time><b>${EVENT[e.kind][0]}</b><span>${esc(EVENT[e.kind][1](e))}</span></li>`)
    .join("");
