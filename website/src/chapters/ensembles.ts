import { facts } from "../data";
import { blob } from "../site";
import { chapterClose, chapterOpen, embed, escape, figure, section, spell, type Chapter } from "../parts";

const nModes = facts.modes.modes.length;
const nCats = facts.modes.categories.length;
const nPresets = facts.modes.presets.length;
const core = facts.modes.modes.filter((m) => m.tier === "core").length;

export const ensembles: Chapter = {
  id: "ensembles",
  number: "08",
  label: "Reasoning ensembles",
  short: "Ensembles",
  icon: "modes",
  colour: "#f5c2e7",
  title: "Ask a hard question *several ways at once*.",
  thesis: `\`ntm ensemble\` gives one question to several agents, each told to reason a different way, then merges what they find and can file the findings as Beads tasks.`,
  sections: [["modes", "The mode catalog"]],
  blurb: `ntm ensemble puts one question to several agents, each in a different reasoning mode, and merges their findings. ${nModes} modes, ${nPresets} built-in ensembles.`,
  facts: [
    [String(nModes), "reasoning modes in the catalog"],
    [String(nCats), "families, from formal logic to meta-reasoning"],
    [String(core), "in the default core tier"],
    [String(nPresets), "built-in ensembles for common jobs"],
  ],
};

export function renderEnsembles() {
  const modes = facts.modes.modes.map((m) => ({ id: m.id, code: m.code, name: m.name, cat: m.category, l: m.letter, tier: m.tier, s: m.short }));
  const presets = facts.modes.presets.map((p) => ({ n: p.name, d: p.display_name, desc: p.description, m: p.modes, s: p.strategy }));
  const first = presets[0]!;
  return (
    chapterOpen(ensembles) +
    section({
      id: "modes",
      eyebrow: "ntm ensemble",
      title: `${spell(nModes, true)} reasoning modes, *${spell(nPresets)} built-in ensembles*.`,
      kicker: `Every square is a mode; brighter squares are the core tier. Pick an ensemble to light the modes it uses and see how it merges their answers.`,
      more: ["Read ensembles.go", blob("internal/ensemble/ensembles.go")],
      body: figure({
        name: "modes",
        todo: "Pick an ensemble, or point at a mode",
        kind: "source",
        source: ["ensemble"],
        room: [1220, 720, 520],
        body: `<div class="ens">
<div class="ens-presets" role="group" aria-label="Built-in ensembles">${presets.map((p, i) => `<button type="button" class="tag" data-p="${i}" aria-pressed="${i === 0}">${escape(p.d)}</button>`).join("")}</div>
<div class="ens-grid" data-grid role="group" aria-label="The ${nModes} reasoning modes; arrow keys move between them">${facts.modes.categories
          .map((cat) => {
            const ms = modes.filter((m) => m.cat === cat);
            return `<div class="fam"><p class="micro"><span>${escape(ms[0]?.l ?? "")}</span>${escape(cat)}</p><ul>${ms
              .map((m) => `<li><button type="button" class="mode ${m.tier}" data-id="${m.id}" data-on="${first.m.includes(m.id)}" tabindex="${m.id === modes[0]!.id ? 0 : -1}" title="${escape(`${m.code} ${m.name}: ${m.s}`)}"><span class="sr">${escape(`${m.code} ${m.name}`)}</span></button></li>`)
              .join("")}</ul></div>`;
          })
          .join("")}</div>
<div class="ens-out" aria-live="polite"><div class="ens-preset" data-preset></div><div class="ens-mode" data-mode><p class="muted">Point at or tap a square to read the mode.</p></div></div>
</div>${embed("modes", modes)}${embed("presets", presets)}`,
        note: "From the embedded mode catalog and `EmbeddedEnsembles`, read when this page was built. Each mode runs in its own pane with its own instructions; `ntm ensemble synthesize` merges the outputs and `ntm ensemble export-findings` turns them into Beads.",
      }),
    }) +
    chapterClose
  );
}
