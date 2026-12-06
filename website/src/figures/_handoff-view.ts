/**
 * How the Recover chapter's handoff figure draws the engine's `handoff` answer: the prompt recovery puts in front
 * of a fresh agent, the validator's errors, and the quality report. Printed at build by src/chapters/recover.ts and
 * redrawn in the browser by figures/handoff.ts.
 */
import { esc, type DemoCalls } from "./lib";

export type HandoffOut = DemoCalls["handoff"][1];

/** When the next agent reads the handoff: minutes after its updated_at, else created_at; noDate when it has neither. */
export function readAt(yaml: string, minutes: number, noDate: string) {
  const stamp = (k: string) => yaml.match(new RegExp(`^${k}:[ \\t]*["']?([0-9][^"'\\s#]*)`, "m"))?.[1];
  const base = Date.parse(stamp("updated_at") ?? stamp("created_at") ?? "");
  return Number.isNaN(base) ? noDate : new Date(base + minutes * 60_000).toISOString().replace(/\.000Z$/, "Z");
}

/** The prompt as the agent receives it, character for character; only its **bold** and headings are drawn as such. */
export function prompt(text: string) {
  if (!text.trim()) return `<span class="hp-empty">Nothing to inject: the handoff has no goal, task, steps, decisions or findings.</span>`;
  return esc(text)
    .split("\n")
    .map((l) => (l.startsWith("## ") ? `<span class="hp-h">${l}</span>` : l.replace(/\*\*(.+?)\*\*/g, '<span class="hp-b">**$1**</span>')))
    .join("\n");
}

/** UTF-8 bytes, against the 2,000 bytes (500 tokens) `ntm spawn` allows a handoff in a recovery prompt. */
export const bytes = (text: string) => new TextEncoder().encode(text).length;

const LABEL: Record<string, string> = {
  coverage: "Coverage",
  recency: "Recency",
  actionability: "Actionability",
  source_traceability: "Traceability",
};

/** A ring for the overall score, a bar per dimension, and the hints NTM gives for raising it. */
export function quality(o: HandoffOut) {
  const q = o.quality;
  const C = 2 * Math.PI * 34;
  const dims = q.dimensions
    .map((d) => `<li><span>${esc(LABEL[d.name] ?? d.name)}</span><i class="hq-bar"><i style="transform:scaleX(${d.score / 100})"></i></i><b>${d.score}</b></li>`)
    .join("");
  const hints = (q.hints ?? []).map((h) => `<li>${esc(h)}</li>`).join("");
  const reasons = (q.reasons ?? []).map((r) => `<code>${esc(r)}</code>`).join("");
  return `<div class="hq-top"><svg class="hq-ring ${q.status}" viewBox="0 0 80 80" aria-hidden="true"><circle cx="40" cy="40" r="34"/><circle class="v" cx="40" cy="40" r="34" stroke-dasharray="${((q.score / 100) * C).toFixed(1)} ${C.toFixed(1)}"/></svg><p class="hq-score"><b>${q.score}</b><span class="hq-status ${q.status}">${q.status}</span></p></div>
<ul class="hq-dims">${dims}</ul>${reasons ? `<p class="hq-reasons">${reasons}</p>` : ""}${hints ? `<ul class="hq-hints">${hints}</ul>` : ""}`;
}

export function validity(o: HandoffOut) {
  return o.valid
    ? `<span class="hv ok">Valid handoff</span>`
    : o.errors.map((e) => `<span class="hv no"><code>${esc(e.field)}</code> ${esc(e.message)}</span>`).join("");
}
