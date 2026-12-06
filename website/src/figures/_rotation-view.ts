/**
 * How the Recover chapter's rotation figure draws: the readings and the forecaster's advisories on a chart, the
 * advisories as a list, and the lease's steps as NTM answered them. Pure functions of their inputs, so
 * src/chapters/recover.ts prints the default state at build and figures/rotation.ts redraws it in the browser.
 */
import { esc, type DemoCalls, type LifecycleStep } from "./lib";

export type Forecast = DemoCalls["forecast"][1];
export type Lifecycle = DemoCalls["lifecycle"][1];
export type Reading = DemoCalls["forecast"][0]["readings"][number];
/** The figure's pane: a steady climb sampled every step_seconds, and what follows the rotation threshold. */
export interface Climb {
  key: string;
  generation: string;
  context_limit: number;
  start_tokens: number;
  start: string;
  step_seconds: number;
  span_minutes: number;
  stop_at: number;
  /** Tokens a minute, and the slider's range for it. */
  rate: number;
  min_rate: number;
  max_rate: number;
  rate_step: number;
  /** The rotation threshold the figure sets, and where usage lands after compaction, strong or weak. */
  threshold: number;
  compact_to: number;
  weak_to: number;
  next_key: string;
  next_generation: string;
  next_start: number;
}
export interface Series {
  readings: Reading[];
  /** The first reading past the rotation threshold, or -1. */
  trigger: number;
}

export const pct = (n: number) => `${Math.round(n * 100)}%`;
export const num = (n: number) => Math.round(n).toLocaleString("en-US");
const two = (n: number) => String(n).padStart(2, "0");

/** The pane's readings at a given rate: a steady climb, then compaction or a hand-off. The build and the page both ask with these. */
export function series(c: Climb, rate: number, weak: boolean): Series {
  const of = (f: number) => Math.round(f * c.context_limit);
  const start = Date.parse(c.start);
  const out: Reading[] = [];
  let tokens = c.start_tokens;
  let key = c.key;
  let gen = c.generation;
  let trigger = -1;
  for (let k = 0; k * c.step_seconds <= c.span_minutes * 60; k++) {
    if (k === 0) {
      /* the first reading */
    } else if (trigger >= 0 && k === trigger + 1) tokens = of(weak ? c.weak_to : c.compact_to);
    else if (trigger >= 0 && k === trigger + 2 && weak) {
      key = c.next_key;
      gen = c.next_generation;
      tokens = of(c.next_start);
    } else tokens += Math.trunc((rate * c.step_seconds) / 60);
    if (tokens > c.stop_at * c.context_limit) break;
    out.push({ key, generation: gen, tokens, context_limit: c.context_limit, observed_at: new Date(start + k * c.step_seconds * 1000).toISOString().replace(/\.000Z$/, "Z") });
    if (trigger < 0 && tokens > c.threshold * c.context_limit) trigger = k;
  }
  return { readings: out, trigger };
}

/** The chart's frame: a wide one, or a narrower and taller one whose labels stay legible on a phone. */
export const FRAMES = {
  wide: { W: 720, H: 262, L: 44, R: 14, T: 14, B: 28, every: 5 },
  narrow: { W: 400, H: 290, L: 34, R: 10, T: 14, B: 26, every: 15 },
} as const;
export type Frame = (typeof FRAMES)[keyof typeof FRAMES];

export function geometry(c: Climb, f: Frame) {
  return {
    x: (k: number) => f.L + ((k * c.step_seconds) / 60 / c.span_minutes) * (f.W - f.L - f.R),
    y: (u: number) => f.T + (1 - u) * (f.H - f.T - f.B),
  };
}
const at = (r: Reading) => r.tokens / r.context_limit;
const indexOf = (s: Series, t: string) => s.readings.findIndex((r) => r.observed_at === t);

/** Where each pane's readings run: [first, last] for the original pane, then for the replacement if there is one. */
export function panes(c: Climb, s: Series): [number, number][] {
  const split = s.readings.findIndex((r) => r.key !== c.key);
  return split < 0 ? [[0, s.readings.length - 1]] : [[0, split - 1], [split, s.readings.length - 1]];
}

export function path(c: Climb, s: Series, f: Frame, from: number, to: number) {
  const { x, y } = geometry(c, f);
  const pts = s.readings.slice(from, to + 1).map((r, i) => `${x(from + i).toFixed(1)} ${y(at(r)).toFixed(1)}`);
  return pts.length > 1 ? `M${pts.join("L")}` : "";
}

/** The whole chart, every reading drawn and every marker shown; a run hides what it hasn't reached yet. */
export function chart(c: Climb, s: Series, fc: Forecast, f: Frame) {
  const { x, y } = geometry(c, f);
  const { W, H, L, R, B } = f;
  let o = "";
  for (const p of [0, 0.25, 0.5, 0.75, 1]) o += `<line class="grid" x1="${L}" x2="${W - R}" y1="${y(p)}" y2="${y(p)}"/><text x="${L - 7}" y="${y(p) + 4}" text-anchor="end">${pct(p)}</text>`;
  for (let mi = 0; mi <= c.span_minutes; mi += f.every) o += `<text x="${x((mi * 60) / c.step_seconds)}" y="${H - 8}" text-anchor="middle">${mi}m</text>`;
  o += `<line class="gate warn" x1="${L}" x2="${W - R}" y1="${y(0.7)}" y2="${y(0.7)}"/><text class="gate-t warn" x="${L + 6}" y="${y(0.7) + 14}">warning needs &gt; 70%</text>`;
  o += `<line class="gate urgent" x1="${L}" x2="${W - R}" y1="${y(0.75)}" y2="${y(0.75)}"/><text class="gate-t urgent" x="${L + 6}" y="${y(0.75) - 6}">urgent needs &gt; 75%</text>`;
  o += `<line class="thr" x1="${L}" x2="${W - R}" y1="${y(c.threshold)}" y2="${y(c.threshold)}"/><text class="thr-t" x="${L + 6}" y="${y(c.threshold) - 6}">rotation threshold · ${pct(c.threshold)} here</text>`;
  panes(c, s).forEach(([a, b], g) => {
    const d = path(c, s, f, a, b);
    o += `<path class="use ghost g${g + 1}" d="${d}"/><path class="use g${g + 1}" data-pane="${g}" d="${d}"/>`;
  });
  if (s.trigger >= 0) {
    const r = s.readings[s.trigger]!;
    o += `<g class="trig on" data-k="${s.trigger}"><circle cx="${x(s.trigger)}" cy="${y(at(r))}" r="6"/><text x="${x(s.trigger) + 9}" y="${y(at(r)) + 16}">rotate</text></g>`;
  }
  fc.forecasts.forEach((a, i) => {
    const k = indexOf(s, a.observed_at);
    if (k < 0) return;
    const yy = y(a.usage);
    o += `<g class="mk on ${a.level}" data-k="${k}"><line x1="${x(k)}" x2="${x(k)}" y1="${yy}" y2="${H - B}"/><circle cx="${x(k)}" cy="${yy}" r="8.5"/><text x="${x(k)}" y="${yy + 3.8}" text-anchor="middle">${i + 1}</text></g>`;
  });
  const last = s.readings.at(-1);
  if (last) o += `<circle class="head g${last.key === c.key ? 1 : 2}" r="5" cx="${x(s.readings.length - 1).toFixed(1)}" cy="${y(at(last)).toFixed(1)}"/>`;
  return o;
}

/** Each advisory the forecaster raised: when, its level, usage, the time it forecasts is left, and the rate it saw. */
export function advisories(s: Series, fc: Forecast) {
  return fc.forecasts.length
    ? fc.forecasts
        .map((a, i) => `<li class="ad on ${a.level}" data-k="${indexOf(s, a.observed_at)}"><span class="ad-n">${i + 1}</span><b>${a.level}</b><span>${a.observed_at.slice(11, 16)} · <b>${pct(a.usage)}</b> used · <b>${a.minutes_to_exhaustion.toFixed(1)}</b> min left at ${num(a.tokens_per_minute)} tok/min</span></li>`)
        .join("")
    : `<li class="ad none">No advisory: at this pace the forecaster sees no exhaustion within 15 minutes while usage is over 70%.</li>`;
}

/** The lease's steps up to one, each with NTM's answer: the state it moved to, or the code it was refused with. */
export function steps(input: LifecycleStep[], out: Lifecycle, upto: number) {
  return out.steps
    .slice(0, upto + 1)
    .map((o, i) => {
      const st = input[i]!;
      const res = o.ok ? `<span class="st-res ok">${esc(o.after?.history.at(-1)?.split("→").pop() ?? "ok")}</span>` : `<span class="st-res no">${esc(o.error_code ?? "refused")}</span>`;
      return `<li class="st ${o.ok ? "ok" : "no"}"><span class="st-n">${two(i + 1)}</span><span class="st-op">${esc(st.op)}${st.to ? ` → ${esc(st.to)}` : ""}</span><code class="st-who">${esc(st.owner)}</code>${res}</li>`;
    })
    .join("");
}

/** The state after a step, and every state the pane has passed through by then. */
export function where(out: Lifecycle, upto: number) {
  const now = out.steps.slice(0, upto + 1).findLast((o) => o.after)?.after;
  return { now: now?.state, seen: new Set((now?.history ?? []).flatMap((h) => h.split("→"))) };
}

/** What a lifecycle step did, in a sentence. */
export function told(s: LifecycleStep, o: Lifecycle["steps"][number]) {
  const who = `<code>${esc(s.owner)}</code>`;
  const moved = esc(o.after?.history.at(-1) ?? "");
  if (!o.ok) {
    if (o.error_code === "lease_held") return `${who} asks for the pane and is refused: <code>lease_held</code>. One engine at a time.`;
    if (o.error_code === "invalid_transition") return `${who} tries to jump to <code>${esc(s.to ?? "")}</code> and is refused: <code>invalid_transition</code>.`;
    return `${who} is refused: <code>${esc(o.error_code ?? "error")}</code>.`;
  }
  switch (s.op) {
    case "acquire":
      return `${who} takes the pane’s lease for <code>${esc(s.kind ?? "")}</code>: <code>${moved}</code>. The pane takes no new work.`;
    case "transition":
      return s.to === "handing_off"
        ? `<code>${moved}</code>: a replacement pane starts, and the handoff goes to it.`
        : s.to === "verifying"
          ? `<code>${moved}</code>: the replacement confirms it has the handoff.`
          : `<code>${moved}</code>.`;
    case "complete":
      return `<code>${esc(o.after?.history.slice(-2).join(", ") ?? "")}</code>: the task moves to the replacement and the lease is released.`;
    case "abort":
      return `<code>${moved}</code>: ${esc(s.reason ?? "aborted")}. The lease is released.`;
    case "fail":
      return `<code>${moved}</code>: the pane waits at checkpoint <code>${esc(o.after?.last_checkpoint ?? "")}</code>, with the hint “${esc(o.after?.recovery_hint ?? "")}”.`;
  }
  return "";
}
