import { $, esc, put, segmented, slider } from "./lib";

/** How the first prompts of a fresh swarm land, with and without --stagger-mode=fixed. */
const READ = 8; // seconds from prompt to reading the ready queue
const COMMIT = 4; // seconds from reading to the claim being committed
const RETRY = 6; // seconds before a refused agent looks again
const TASKS = ["bd-3u9", "bd-26s", "bd-3co", "bd-2aw", "bd-41k", "bd-1qz", "bd-4m7", "bd-0xe"];

/** The chart's height in viewBox units for a number of agents, shared with the build so the first frame keeps its size. */
export const chartHeight = (agents: number) => 22 + Math.min(34, 236 / agents) * agents + 34;

interface Mark {
  t: number;
  kind: "prompt" | "claim" | "refused";
  task?: string;
}

export function simulate(agents: number, stagger: boolean, delay: number) {
  const lanes: Mark[][] = Array.from({ length: agents }, () => []);
  const claimed = new Map<string, number>(); // task -> commit time
  type Ev = { t: number; agent: number; kind: "read" | "commit"; task?: string };
  const queue: Ev[] = [];
  for (let i = 0; i < agents; i++) {
    const at = stagger ? i * delay : i * 0.6;
    lanes[i]!.push({ t: at, kind: "prompt" });
    queue.push({ t: at + READ, agent: i, kind: "read" });
  }
  let refused = 0;
  let lastStart = 0;
  while (queue.length) {
    queue.sort((a, b) => a.t - b.t || a.agent - b.agent);
    const ev = queue.shift()!;
    if (ev.kind === "read") {
      // The agent sees claims committed before it looked, not ones in flight.
      const task = TASKS.find((t) => !(claimed.has(t) && claimed.get(t)! <= ev.t));
      if (!task) continue;
      queue.push({ t: ev.t + COMMIT, agent: ev.agent, kind: "commit", task });
    } else {
      const task = ev.task!;
      if (claimed.has(task)) {
        refused++;
        lanes[ev.agent]!.push({ t: ev.t, kind: "refused", task });
        queue.push({ t: ev.t + RETRY, agent: ev.agent, kind: "read" });
      } else {
        claimed.set(task, ev.t);
        lanes[ev.agent]!.push({ t: ev.t, kind: "claim", task });
        lastStart = Math.max(lastStart, ev.t);
      }
    }
  }
  return { lanes, refused, lastStart };
}

const clock = (s: number) => `${Math.floor(s / 60)}:${String(Math.round(s % 60)).padStart(2, "0")}`;

/** The chart and the line under it for one setting: the build prints the default, the page redraws each change. */
export function view(agents: number, stagger: boolean, delay: number) {
  const { lanes, refused, lastStart } = simulate(agents, stagger, delay);
  const end = Math.max(60, ...lanes.flat().map((m) => m.t)) + 14;
  const W = 640;
  const left = 56;
  const right = 16;
  const lane = Math.min(34, 236 / agents);
  const top = 22;
  // A claim's pill runs 56 units right of its time, so the last one keeps that much room at the end.
  const x = (t: number) => left + (t / end) * (W - left - right - 56);
  let out = "";
  // Time axis
  const step = end > 600 ? 120 : end > 240 ? 60 : end > 90 ? 30 : 10;
  for (let t = 0; t <= end; t += step) {
    out += `<line class="grid" x1="${x(t)}" x2="${x(t)}" y1="${top - 8}" y2="${top + lane * agents}"/><text x="${x(t)}" y="${top + lane * agents + 18}" text-anchor="middle">${clock(t)}</text>`;
  }
  lanes.forEach((marks, i) => {
    const y = top + lane * i + lane / 2;
    out += `<text class="label" x="${left - 10}" y="${y + 4}" text-anchor="end">cc_${i + 1}</text><line class="axis" x1="${left}" x2="${W - right}" y1="${y}" y2="${y}"/>`;
    for (const m of marks) {
      const mx = x(m.t);
      if (m.kind === "prompt") out += `<path class="prompt" d="M${mx - 5} ${y - 6}l5 6-5 6z"><title>Prompt delivered at ${clock(m.t)}</title></path>`;
      else if (m.kind === "claim")
        out += `<g class="claim"><rect x="${mx - 2}" y="${y - 9}" width="58" height="18" rx="9"/><text x="${mx + 27}" y="${y + 4}" text-anchor="middle">${esc(m.task!)}</text><title>Claimed ${m.task} at ${clock(m.t)}</title></g>`;
      else out += `<g class="refused"><circle cx="${mx}" cy="${y}" r="7"/><path d="M${mx - 3} ${y - 3}l6 6M${mx + 3} ${y - 3}l-6 6"/><title>Claim on ${m.task} refused at ${clock(m.t)}: another agent had it</title></g>`;
    }
  });
  const verdict =
    refused === 0
      ? `<b class="ok-text">No refused claims.</b> Each agent found a different task. The last one started work at ${clock(lastStart)}.`
      : `<b class="no-text">${refused} refused claim${refused === 1 ? "" : "s"} without stagger.</b> Agents asked at the same moment and went for the same task. Switch on <code>--stagger-mode=fixed</code> to clear them.`;
  return { viewBox: `0 0 ${W} ${chartHeight(agents)}`, inner: out, verdict };
}

export default function mount(root: HTMLElement) {
  const svg = $<SVGSVGElement>(".stagger-art", root);
  const verdict = $("[data-verdict]", root);
  const delayInput = root.querySelector<HTMLElement>('[data-range="delay"]')!;
  let mode = "fixed";
  let delay = 90;
  let agents = 5;

  // At mount this is what the build printed, so nothing is written.
  function draw() {
    delayInput.classList.toggle("off", mode === "none");
    const v = view(agents, mode === "fixed", delay);
    if (svg.getAttribute("viewBox") !== v.viewBox) svg.setAttribute("viewBox", v.viewBox);
    put(svg, v.inner);
    put(verdict, v.verdict);
  }

  segmented(root, "mode", (v) => {
    mode = v;
    draw();
  });
  slider(root, "delay", (v) => `${v} s`, (v) => {
    delay = v;
    draw();
  });
  slider(root, "agents", (v) => String(v), (v) => {
    agents = v;
    draw();
  });
  draw();
}
