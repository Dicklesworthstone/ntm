import { TOOLS } from "./chapters/tmux";
import { facts } from "./data";
import type { Chapter } from "./parts";

/** One thing the palette can find: its kind, its name, a line about it, where it lives, and what to do on arrival. */
export interface Entry {
  k: string;
  t: string;
  d?: string;
  h: string;
  /** Fill the robot explorer's search with this. */
  q?: string;
  /** Open this mode in the ensemble figure. */
  m?: string;
}

const plain = (s: string) => s.replace(/\*|`/g, "");

/** The search index, built from the same sources as the page, and embedded in it. */
export function searchIndex(chapters: Chapter[]) {
  const out: Entry[] = [
    { k: "Overview", t: "How NTM fits together", d: "Who drives it, the loop it runs, the panes it drives and what it keeps.", h: "#how" },
    { k: "Overview", t: "Install", d: "The install script, Homebrew, Docker or from source, and a first session.", h: "#install" },
  ];
  for (const c of chapters) {
    out.push({ k: `${c.number} Chapter`, t: `${c.short}: ${plain(c.title)}`, d: c.blurb, h: `#${c.id}` });
    for (const [id, label] of c.sections) out.push({ k: c.short, t: label, h: `#${id}` });
  }
  for (const h of facts.harnesses) out.push({ k: "Agent CLI", t: h.DisplayName, d: `--${h.Type} · ${h.Provider}`, h: "#harnesses" });
  for (const r of facts.robot.commands) out.push({ k: "Robot command", t: r.flag, d: r.summary ?? r.description ?? "", h: "#robot", q: r.flag });
  for (const m of facts.modes.modes) out.push({ k: "Reasoning mode", t: `${m.code} ${m.name}`, d: m.short, h: "#modes", m: m.id });
  for (const p of facts.modes.presets) out.push({ k: "Ensemble", t: p.display_name, d: p.description, h: "#modes" });
  for (const [n, , , does] of TOOLS) out.push({ k: "Optional tool", t: n, d: plain(does), h: "#integrations" });
  return `<script type="application/json" id="ntm-search">${JSON.stringify(out).replaceAll("<", "\\u003c")}</script>`;
}
