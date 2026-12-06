/**
 * How the Ensembles chapter's mode catalog draws an ensemble and a mode. Printed at build by
 * src/chapters/ensembles.ts and redrawn in the browser by figures/modes.ts.
 */
export interface Mode {
  id: string;
  code: string;
  name: string;
  cat: string;
  l: string;
  tier: string;
  s: string;
}
export interface Preset {
  n: string;
  d: string;
  desc: string;
  m: string[];
  s: string;
}

const esc = (s: string) => s.replaceAll("&", "&amp;").replaceAll("<", "&lt;").replaceAll(">", "&gt;").replaceAll('"', "&quot;");

/** The ensemble: its command, what it is for, how it merges, and each mode it runs (one pane each). */
export function preset(p: Preset, byId: Map<string, Mode>) {
  const modes = p.m
    .map((id) => byId.get(id))
    .filter((m): m is Mode => !!m)
    .map((m) => `<li><button type="button" class="ens-pick" data-mode-id="${m.id}"><code>${esc(m.code)}</code>${esc(m.name)}</button></li>`)
    .join("");
  return `<p class="micro"><code>ntm ensemble ${esc(p.n)} "…"</code></p><h4>${esc(p.d)}</h4><p>${esc(p.desc)}.</p><p class="strategy">${p.m.length} panes, one mode each · merged by the <code>${esc(p.s)}</code> strategy</p><ol class="mode-list ens-chips">${modes}</ol>`;
}

/** One mode: its code, family and tier, its name, and what it does. */
export function mode(m: Mode, inPreset: boolean) {
  return `<p class="micro"><span class="ens-code">${esc(m.code)}</span>${esc(m.cat)} · ${esc(m.tier)} tier${inPreset ? ' · <b class="ens-in">in this ensemble</b>' : ""}</p><h4>${esc(m.name)}</h4><p>${esc(m.s)}</p>`;
}
