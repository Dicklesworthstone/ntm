/**
 * How the Protect chapter's policy figure draws the engine's `explain` answer: the pieces internal/policy took a
 * command apart into, each with its verdict, and the verdict that wins. Printed at build by src/chapters/protect.ts
 * and redrawn in the browser by figures/policy.ts, so both draw it the same way.
 */
import type { DemoCalls } from "./lib";

export type Explained = DemoCalls["explain"][1];

const esc = (s: string) => s.replaceAll("&", "&amp;").replaceAll("<", "&lt;").replaceAll(">", "&gt;").replaceAll('"', "&quot;");

export const ACTION: Record<string, [cls: string, label: string, short: string]> = {
  block: ["block", "Blocked", "blocked"],
  approve: ["approve", "Needs approval", "needs approval"],
  allow: ["allow", "Allowed", "allowed"],
  none: ["none", "Allowed", "no rule · runs"],
};

const two = (n: number) => String(n).padStart(2, "0");

/** The piece whose verdict is the answer: the first with the winning rule. */
export const winner = (o: Explained) => o.parts.findIndex((p) => p.rule === o.rule_index && p.action === o.action);

export function pieces(o: Explained) {
  if (!o.parts.length) return `<li class="pp none"><span class="pp-v"><b>Type a command.</b></span></li>`;
  const w = winner(o);
  return o.parts
    .map((p, i) => {
      const [cls, , short] = ACTION[p.action] ?? ACTION.none!;
      return `<li class="pp ${cls}${i === w ? " win" : ""}"><span class="pp-n">${two(i + 1)}</span><code>${esc(p.text)}</code><span class="pp-v"><b>${esc(short)}</b>${p.reason ? `<em>${esc(p.reason)}</em>` : ""}</span></li>`;
    })
    .join("");
}

/** Which piece and which rule decided, as a tally of the pieces by verdict. */
export function why(o: Explained, rules: number) {
  const w = winner(o);
  const tally = (["block", "approve", "allow", "none"] as const)
    .map((a) => [a, o.parts.filter((p) => p.action === a).length] as const)
    .filter(([, n]) => n > 0)
    .map(([a, n]) => `<span class="pz-t ${a}"><b>${n}</b> ${ACTION[a]![2]}</span>`)
    .join("");
  const decided =
    w >= 0
      ? `<span class="pz-d">Piece <b>${two(w + 1)}</b> of ${two(o.parts.length)} decided, by rule <b>${two(o.rule_index + 1)}</b> of ${rules}</span>`
      : o.parts.length
        ? `<span class="pz-d">No rule matched any of the ${o.parts.length === 1 ? "piece" : `${o.parts.length} pieces`}</span>`
        : "";
  return `${decided}<span class="pz-tally">${tally}</span>`;
}

export const verdict = (o: Explained) => ACTION[o.action] ?? ACTION.allow!;
export const reason = (o: Explained, typed = true) => o.reason ?? (typed ? "No rule matched any piece, so the command runs." : "Type a command.");
export const counted = (o: Explained) => `${o.parts.length} ${o.parts.length === 1 ? "piece" : "pieces"}`;
