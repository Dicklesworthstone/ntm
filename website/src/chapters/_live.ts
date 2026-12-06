/**
 * The marks every answer from NTM's Go wears, in the live console (src/theater.ts) and in each chapter figure
 * that runs the engine: a timing badge that reads "printed at build" until the browser's own answer replaces
 * it, a line that says whether that answer matches the printed one, the packages it runs, and a link to a tab
 * of the live console. figures/_live.ts updates the same markup in the browser.
 */
import { escape, icon } from "../parts";

/** The badge on a live answer: what runs, and how long NTM's Go took on it once the browser has answered. */
export const timing = (runs: string, key = "") =>
  `<p class="lv-time" data-time${key ? `="${key}"` : ""}><i aria-hidden="true"></i><span data-runs>${escape(runs)}</span><span data-ms>printed at build</span></p>`;

/** The line that says whether the browser's answer is the one printed at build. */
export const parity = () => `<p class="lv-parity" data-parity>Printed at build by the same Go</p>`;

/** Links to the packages an answer comes from: [label, href] pairs. */
export const pkgs = (list: [label: string, href: string][]) =>
  `<p class="lv-pkgs">${list.map(([l, h]) => `<a class="src" href="${h}"><i></i>${escape(l)}</a>`).join("")}</p>`;

/** A link to one tab of the live console under the hero: #live, with that tab selected once the console is up. */
export const tryLive = (tab: string, text: string) =>
  `<a class="lv-try" href="#live" data-live-tab="${escape(tab)}">${icon("bolt")}<span>${escape(text)}</span>${icon("right")}</a>`;

/**
 * The row under a live chapter figure: the parity line, then whatever the figure adds (a timing badge, a legend)
 * and the link to the console. Its packages are linked in the figure's head, as every figure's sources are.
 */
export const foot = (o: { extra?: string; tab?: [tab: string, text: string] } = {}) =>
  `<div class="lv-foot">${parity()}${o.extra ?? ""}${o.tab ? tryLive(...o.tab) : ""}</div>`;
