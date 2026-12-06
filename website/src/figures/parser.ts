import { $, $$, embedded, engine, esc, latest } from "./lib";
import { RECOMMEND } from "./_recommend";
import { liveTabLinks } from "./_live-tab";

/**
 * One pane, read the way NTM reads it. internal/agent's parser (engine parse) sets the flags and
 * internal/agent/types.go GetRecommendation ranks them: rate limited, then error, then working, then idle, the first
 * one set deciding what NTM may do to the pane. internal/health (engine paneHealth) reads the same capture for a
 * crash, the prompt and the provider's rate-limit banner with its reset time. The build printed every capture's
 * reading with the same Go; the page reads the capture again, and anything typed into it, in the engine's worker.
 */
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
export interface Health {
  at_prompt: boolean;
  crashed: boolean;
  rate_limited: boolean;
  issues: { type: string; message: string }[];
  banner?: string;
  wait_seconds?: number;
  reset_hint?: string;
}
export interface Capture {
  label: string;
  file: string;
  hint: string;
  capture: string;
  parse: Reading;
  health: Health;
}
/** A frame of the filmstrip: one capture, and what it shows in the pane's day. */
export interface Frame {
  item: number;
  caption: string;
}

const RUNGS: [key: "rate_limited" | "error" | "working" | "idle", label: string, rec: string][] = [
  ["rate_limited", "Rate limited", "RATE_LIMITED_WAIT"],
  ["error", "Error", "ERROR_STATE"],
  ["working", "Working", "DO_NOT_INTERRUPT"],
  ["idle", "Idle", "SAFE_TO_RESTART"],
];
export const stateOf = (r: Reading): [string, string] =>
  r.rate_limited ? ["limited", "Rate limited"] : r.error ? ["error", "Error"] : r.working ? ["working", "Working"] : r.idle ? ["idle", "Idle"] : ["unknown", "Unknown"];

/** The last lines of a capture, as a thumbnail. */
const tail = (s: string, n = 5) =>
  s
    .split("\n")
    .map((l) => l.replace(/\s+$/, ""))
    .filter((l) => l.trim() && !/^[─━-]{6,}$/.test(l.trim()))
    .slice(-n)
    .map((l) => (l.length > 38 ? `${l.slice(0, 37)}…` : l));

export function filmstrip(items: Capture[], frames: Frame[], on: number) {
  return frames
    .map((f, i) => {
      const c = items[f.item]!;
      const [cls, label] = c.health.crashed ? ["error", "Crashed"] : stateOf(c.parse);
      return `<li><button type="button" class="fr s-${cls}" data-frame="${i}" aria-pressed="${i === on}"><span class="fr-n">${i + 1}</span><pre class="fr-screen" aria-hidden="true">${esc(tail(c.capture).join("\n"))}</pre><span class="fr-state"><i aria-hidden="true"></i>${label}</span><span class="fr-cap">${esc(f.caption)}</span></button></li>`;
    })
    .join("");
}

/** NTM's reading: the state, the ladder that ranks the flags, the health detectors, and the evidence. */
export function readingView(r: Reading, h: Health) {
  const [cls, label] = stateOf(r);
  const win = RUNGS.findIndex(([k]) => r[k]);
  const rec = r.recommendation;
  const ladder = RUNGS.map(([k, name, code], i) => {
    const on = r[k];
    const tag = i === win ? "decides" : on ? "outranked" : "";
    const shown = k === "working" && r.context_low ? "CONTEXT_LOW_CONTINUE" : code;
    return `<li class="rung${on ? " on" : ""}${i === win ? " win" : ""}"><span class="rk">${i + 1}</span><b>${name}</b><code>${shown}</code>${tag ? `<em>${tag}</em>` : ""}</li>`;
  }).join("");
  const ev = [...(r.work_indicators ?? []), ...(r.limit_indicators ?? [])];
  const reset = h.rate_limited ? (h.reset_hint ? h.reset_hint : h.wait_seconds ? `wait ${h.wait_seconds} s` : "banner read") : "";
  return `<div class="rp-top"><p class="micro">NTM reads</p><p class="state-big s-${cls}" data-state>${label}</p>
<p class="rec"><code data-rec>${esc(rec)}</code></p><p class="rec-text" data-rec-text>${esc(RECOMMEND[rec] ?? "")}</p></div>
<div class="rp-block"><p class="micro">Which flag wins <span>GetRecommendation</span></p><ol class="ladder">${ladder}</ol>${win < 0 ? `<p class="ladder-none">No flag set: <code>UNKNOWN</code>, and NTM treats the pane cautiously.</p>` : ""}</div>
<div class="rp-block"><p class="micro">Health check <span>internal/health</span></p><dl class="hl">
<div class="${h.crashed ? "bad" : "good"}"><dt>Crashed</dt><dd>${h.crashed ? "yes" : "no"}</dd></div>
<div class="${h.at_prompt ? "good" : ""}"><dt>At the prompt</dt><dd>${h.at_prompt ? "yes" : "no"}</dd></div>
<div class="${h.rate_limited ? "warn" : "good"}"><dt>Limit banner</dt><dd>${h.rate_limited ? esc(reset) : "none"}</dd></div></dl>
${h.crashed ? `<p class="hl-note">A crashed pane is counted and, with <code>[resilience] auto_restart</code> on, restarted.</p>` : h.rate_limited && h.banner ? `<pre class="hl-banner">${esc(h.banner)}</pre>` : ""}</div>
<div class="rp-ev"><div class="conf"><span>Confidence</span><b data-conf>${r.confidence.toFixed(2)}</b><i><i data-conf-bar style="width:${Math.round(r.confidence * 100)}%"></i></i></div>
<p class="rp-match"><span class="micro">Matched on screen</span>${ev.length ? ev.map((e) => `<code>${esc(e)}</code>`).join(" ") : '<span class="t-dim">no work or limit indicator</span>'}</p></div>`;
}

const fmt = (ms: number) => `${ms < 0.1 ? "<0.1" : ms < 10 ? ms.toFixed(1) : ms.toFixed(0)} ms · Go → wasm`;
const same = (a: unknown, b: unknown) => JSON.stringify(a) === JSON.stringify(b);

export default function mount(root: HTMLElement) {
  const items = embedded<Capture[]>(root, "captures");
  const frames = embedded<Frame[]>(root, "frames");
  const select = $<HTMLSelectElement>("[data-fixture]", root);
  const area = $<HTMLTextAreaElement>("[data-capture]", root);
  const file = $("[data-file]", root);
  const out = $("[data-out]", root);
  const badge = $("[data-engine]", root);
  const parity = $("[data-parity]", root);
  const strip = $("[data-strip]", root);
  let current = frames[0]!.item;
  let edited = false;
  let live: ((capture: string, hint: string) => void) | undefined;

  const show = (r: Reading, h: Health) => (out.innerHTML = readingView(r, h));
  const press = (i: number | null) => {
    for (const b of $$<HTMLButtonElement>("[data-frame]", strip)) b.setAttribute("aria-pressed", String(Number(b.dataset.frame) === i));
  };

  function pick(i: number) {
    current = i;
    edited = false;
    const c = items[i]!;
    area.value = c.capture;
    file.textContent = c.file;
    select.value = String(i);
    const f = frames.findIndex((x) => x.item === i);
    press(f < 0 ? null : f);
    show(c.parse, c.health);
    live?.(c.capture, c.hint);
  }
  strip.addEventListener("click", (e) => {
    const b = (e.target as Element).closest<HTMLButtonElement>("[data-frame]");
    if (b) pick(frames[Number(b.dataset.frame)]!.item);
  });
  select.addEventListener("change", () => pick(Number(select.value)));
  area.addEventListener("input", () => {
    edited = true;
    press(null);
    live?.(area.value, items[current]!.hint);
  });

  liveTabLinks(root);
  engine()
    .then((e) => {
      // While typing, only the reading of the newest capture is shown.
      live = latest(
        async (capture: string, hint: string) => {
          const [[parse, a], [health, b]] = await Promise.all([e.timed.parse(capture, hint), e.timed.paneHealth({ capture, agent_type: hint })]);
          return { parse: JSON.parse(parse) as Reading, health, ms: a + b };
        },
        ({ parse, health, ms }) => {
          show(parse, health);
          badge.dataset.state = "ok";
          $("[data-ms]", badge).textContent = fmt(ms);
          const c = items[current]!;
          const match = !edited && same(parse, c.parse) && same(health, c.health);
          parity.dataset.state = edited ? "yours" : match ? "match" : "differ";
          parity.textContent = edited ? "Your capture, read live" : match ? "✓ Same reading as the build" : "Differs from the build";
        },
      );
      root.dataset.live = "";
      live(area.value, items[current]!.hint);
    })
    .catch((err) => {
      console.error(err);
      area.readOnly = true;
    });
}
