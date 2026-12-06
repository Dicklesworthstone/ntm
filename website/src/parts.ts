import { blob, escape, tree, words } from "./site";

export { escape };

/**
 * The small tag on a figure, saying what it is:
 * `live` runs NTM's own Go code in the page, compiled to WebAssembly;
 * `source` shows data read from NTM's source when the site was built;
 * `example` is a worked example that follows the code but is drawn by the page;
 * `shot` is a screenshot.
 */
export type Kind = "live" | "source" | "example" | "shot";
const KIND: Record<Kind, string> = {
  live: "Runs NTM in your browser",
  source: "Read from the source",
  example: "Worked example",
  shot: "Screenshot",
};

/** Where a figure's contents come from: a label, what it is, and where to check it. */
export const SOURCE = {
  policy: ["internal/policy", "NTM's destructive-command policy, compiled to WebAssembly", tree("internal/policy")],
  parser: ["internal/agent", "NTM's pane-state parser, compiled to WebAssembly", tree("internal/agent")],
  fixtures: ["agent/testdata", "pane captures from the parser's test suite", tree("internal/agent/testdata")],
  harnesses: ["capabilities.go", "the declarative table of built-in harnesses", blob("internal/agent/capabilities.go")],
  capabilities: ["--robot-capabilities", "robot.GetCapabilities(), what the binary reports about itself", blob("internal/robot/capabilities.go")],
  corpus: ["token_corpus", "committed robot-output envelopes, rendered by robot.Render", tree("internal/robot/testdata/token_corpus")],
  openapi: ["openapi.json", "the OpenAPI document generated from the server's router", blob("docs/openapi.json")],
  ensemble: ["internal/ensemble", "the mode catalog and built-in ensembles", tree("internal/ensemble")],
  send: ["internal/tmux", "the send path: transport choice, identity fencing and submission checks", tree("internal/tmux")],
  idempotency: ["operation_idempotency.go", "durable operation ids, receipts and replay", blob("internal/robot/operation_idempotency.go")],
  dispatch: ["internal/dispatch", "where a send is confirmed or failed", tree("internal/dispatch")],
  bv: ["internal/bv", "atomic claims and assignment gates", tree("internal/bv")],
  guards: ["guards_check.go", "the pre-commit and pre-push reservation check", blob("internal/cli/guards_check.go")],
  pipeline: ["internal/pipeline", "receipts, resume modes and recovery", tree("internal/pipeline")],
  rotation: ["internal/rotation", "the shared rotation state machine", tree("internal/rotation")],
  context: ["internal/context", "context accounting and exhaustion forecasts", tree("internal/context")],
  spawn: ["internal/cli/spawn.go", "session creation, staggered prompts and pacing", blob("internal/cli/spawn.go")],
  readme: ["README", "the project README", `${blob("README.md")}`],
  adr: ["ADR-0002", "why tmux stays the control plane", blob("docs/adr/0002-acp-vs-tmux-control-plane.md")],
  tools: ["internal/tools", "one adapter per optional tool, each able to report itself missing", tree("internal/tools")],
  health: ["internal/health", "pane health: at the prompt, crashed, or out of quota with a reset time", tree("internal/health")],
  worksource: ["internal/worksource", "which beads may be dispatched, and why the rest wait", tree("internal/worksource")],
  assign: ["internal/assign", "the planner that matches ready beads to idle panes", tree("internal/assign")],
  reservations: ["internal/reservationpath", "whether two reservation patterns can name the same file", tree("internal/reservationpath")],
  advisor: ["internal/reservationsim", "the risk score ntm locks advise gives each reservation", tree("internal/reservationsim")],
  deadlock: ["deadlock.go", "agents waiting on each other in a circle", blob("internal/coordinator/deadlock.go")],
  handoff: ["internal/handoff", "handoff files: parsed, validated and scored", tree("internal/handoff")],
  recovery: ["internal/recovery", "the context a fresh agent starts with", tree("internal/recovery")],
} as const satisfies Record<string, readonly [string, string, string]>;
export type Source = keyof typeof SOURCE;

export const icon = (name: keyof typeof ICONS) =>
  `<svg viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="1.8" stroke-linecap="round" stroke-linejoin="round" aria-hidden="true">${ICONS[name]}</svg>`;
export const ICONS = {
  search: '<circle cx="11" cy="11" r="7"/><path d="m20 20-3.6-3.6"/>',
  down: '<path d="M12 5v14M6 13l6 6 6-6"/>',
  right: '<path d="M5 12h14M13 6l6 6-6 6"/>',
  left: '<path d="M19 12H5M11 6l-6 6 6 6"/>',
  out: '<path d="M8 6h10v10M18 6 6 18"/>',
  pause: '<path d="M9 5v14M15 5v14"/>',
  play: '<path d="M8 5.5v13l10.5-6.5z"/>',
  redo: '<path d="M4 12a8 8 0 1 0 2.6-5.9M4 4v5h5"/>',
  step: '<path d="M6 5.5v13l9-6.5zM18 5v14"/>',
  menu: '<path d="M4 8h16M4 16h16"/>',
  check: '<path d="m5 12.5 4.5 4.5L19 7.5"/>',
  cross: '<path d="M6 6l12 12M18 6 6 18"/>',
  copy: '<rect x="8.5" y="8.5" width="11" height="11" rx="2.5"/><path d="M15.5 8.5V6a1.5 1.5 0 0 0-1.5-1.5H6A1.5 1.5 0 0 0 4.5 6v8A1.5 1.5 0 0 0 6 15.5h2.5"/>',
  star: '<path d="m12 3.6 2.6 5.3 5.8.8-4.2 4.1 1 5.8-5.2-2.7-5.2 2.7 1-5.8-4.2-4.1 5.8-.8z"/>',
  panes: '<rect x="3.5" y="4" width="17" height="16" rx="2.5"/><path d="M12 4v12M12 10h8.5M3.5 16h17"/>',
  eye: '<path d="M2.5 12S6 5.5 12 5.5 21.5 12 21.5 12 18 18.5 12 18.5 2.5 12 2.5 12z"/><circle cx="12" cy="12" r="2.8"/>',
  send: '<path d="M4 12 20 4l-4.5 16-3.5-6.5z"/><path d="M12 13.5 20 4"/>',
  graph: '<circle cx="6" cy="6" r="2.2"/><circle cx="18" cy="7" r="2.2"/><circle cx="7" cy="18" r="2.2"/><circle cx="17.5" cy="17.5" r="2.2"/><path d="M8 7l7.8.2M6.3 8.2l.5 7.6M8.9 17.9h6.5M17.8 9.2l-.2 6.1"/>',
  shield: '<path d="M12 3 4.5 6v5.6c0 4.4 3.1 7.9 7.5 9.4 4.4-1.5 7.5-5 7.5-9.4V6z"/><path d="m9 12 2.2 2.2L15.3 10"/>',
  lifebuoy: '<circle cx="12" cy="12" r="8.5"/><circle cx="12" cy="12" r="3.5"/><path d="m6 6 3.5 3.5M14.5 14.5 18 18M18 6l-3.5 3.5M9.5 14.5 6 18"/>',
  robot: '<rect x="5" y="7.5" width="14" height="11" rx="3"/><path d="M12 3.5v4M9.5 12.5h.01M14.5 12.5h.01M9.5 15.5h5"/>',
  modes: '<circle cx="12" cy="12" r="2.5"/><circle cx="12" cy="4.5" r="1.6"/><circle cx="18.5" cy="16" r="1.6"/><circle cx="5.5" cy="16" r="1.6"/><path d="M12 6.1v3.4M17.1 15.2l-3-1.7M6.9 15.2l3-1.7"/>',
  terminal: '<rect x="3" y="4.5" width="18" height="15" rx="2.5"/><path d="m7 10 3 2.5L7 15M12.5 15H17"/>',
  lock: '<rect x="5" y="11" width="14" height="9" rx="2"/><path d="M8 11V8a4 4 0 0 1 8 0v3"/>',
  bolt: '<path d="m13 2-7 11h5l-1 9 8-12h-5.5z"/>',
  branch: '<circle cx="6" cy="6" r="2.2"/><circle cx="6" cy="18" r="2.2"/><circle cx="18" cy="9" r="2.2"/><path d="M6 8.2v7.6M18 11.2c0 3-3 4-6.5 4.5"/>',
  snapshot: '<rect x="3.5" y="6.5" width="17" height="13" rx="2.5"/><circle cx="12" cy="13" r="3.4"/><path d="M8.5 6.5 10 4h4l1.5 2.5"/>',
  chat: '<path d="M4.5 5.5h15v10h-8l-4.5 3.5v-3.5H4.5z"/>',
  handoff: '<path d="M4 9h12l-3.5-3.5M20 15H8l3.5 3.5"/>',
  receipt: '<path d="M6 3.5h12v17l-2-1.4-2 1.4-2-1.4-2 1.4-2-1.4-2 1.4z"/><path d="M9 8h6M9 11.5h6M9 15h4"/>',
  chain: '<path d="M10 14a3.5 3.5 0 0 0 5 0l3-3a3.5 3.5 0 0 0-5-5l-1 1"/><path d="M14 10a3.5 3.5 0 0 0-5 0l-3 3a3.5 3.5 0 0 0 5 5l1-1"/>',
  clock: '<circle cx="12" cy="12" r="8.5"/><path d="M12 7.5V12l3 2"/>',
  user: '<circle cx="12" cy="8" r="3.5"/><path d="M5 20c.8-3.8 3.6-5.5 7-5.5s6.2 1.7 7 5.5"/>',
  plug: '<path d="M9 3.5V8M15 3.5V8M6.5 8h11v3a5.5 5.5 0 0 1-11 0zM12 16.5v4"/>',
} as const;

/** A heading with one phrase picked out: `Run a swarm *in tmux*.` */
export const title = (s: string) => escape(s).replace(/\*(.+?)\*/g, '<em class="g">$1</em>');

/**
 * Words of the trade, defined where they first appear: `[[Agent Mail]]` in copy draws the word with a
 * definition that opens on hover or focus. Each definition is the one the Terminal chapter's tool list gives.
 */
const GLOSSARY: Record<string, string> = {
  "Agent Mail": "Agent identities, messages, file reservations and build slots.",
  Beads: "The task database NTM claims work from, atomically, in its SQLite file.",
  dcg: "A second destructive-command check, also on text NTM sends to non-Claude panes.",
};
let defined = 0;
const term = (word: string) => {
  const def = GLOSSARY[word];
  if (!def) throw new Error(`No definition for [[${word}]]`);
  const id = `def-${++defined}`;
  return `<span class="term" tabindex="0" aria-describedby="${id}">${word}<span class="def" role="tooltip" id="${id}">${escape(def)}</span></span>`;
};

/** Inline copy: `code`, **bold**, [links](url) and [[defined words]]. The text is ours, and is escaped all the same.
 *  A long command is marked so that it may wrap on a phone; a short flag never splits. */
export const copy = (s: string) =>
  escape(s)
    .replace(/\[\[(.+?)\]\]/g, (_, w: string) => term(w))
    .replace(/`(.+?)`/g, (_, c: string) => (c.length > 22 ? `<code class="long">${words(c)}</code>` : `<code>${c}</code>`))
    .replace(/\*\*(.+?)\*\*/g, "<strong>$1</strong>")
    .replace(/\[(.+?)\]\((.+?)\)/g, (_, text, to) => `<a class="txt" href="${to}">${text}</a>`);

export interface Chapter {
  id: string;
  number: string;
  label: string;
  short: string;
  icon: keyof typeof ICONS;
  colour: string;
  title: string;
  thesis: string;
  sections: [id: string, label: string][];
  /** One plain sentence for link previews of the chapter's own page, `/<id>/`. */
  blurb: string;
  /** The chapter in numbers: a value and what it counts, read from the source where possible. */
  facts: [value: string, label: string][];
}

/**
 * A chapter: on wide screens its title, thesis and four numbers sit in a rail that stays pinned beside its
 * figures as they scroll past (position: sticky, so nothing runs on scroll); on narrow ones they head it.
 * `chapterClose` ends what `chapterOpen` starts, with the chapter's sections in between.
 */
export const chapterOpen = (c: Chapter) => `
<div class="chapter" data-chapter="${c.id}" style="--chapter:${c.colour}">
<section class="wrap chapter-grid" id="${c.id}" aria-labelledby="${c.id}-title">
<div class="rail"><div class="rail-in reveal" data-num="${c.number}">
<p class="kick"><span class="num">${c.number}</span>${icon(c.icon)}${escape(c.label)}</p>
<h2 class="d2" id="${c.id}-title">${title(c.title)}</h2><p class="lede">${copy(c.thesis)}</p>
<dl class="facts">${c.facts.map(([v, l]) => `<div><dt>${escape(v)}</dt><dd>${copy(l)}</dd></div>`).join("")}</dl>
<ol class="opener-index" aria-label="In this chapter">${c.sections.map(([id, label], i) => `<li><a href="#${id}"><span class="num">${c.number}.${i + 1}</span>${escape(label)}</a></li>`).join("")}</ol></div></div>
<div class="chapter-body">`;
export const chapterClose = "</div></section></div>";

export function section(o: {
  id: string;
  eyebrow: string;
  title: string;
  kicker?: string;
  /** A link out, to the README or the code: what the link says, and where it goes. */
  more?: [text: string, href: string];
  body: string;
  layout?: "wide" | "split";
  /** In place of the kicker, three short cards: what the figure shows, what to try in it, and why it matters. */
  guide?: { see: string; try: string; why: string };
}) {
  const head = `<p class="kick small"><span class="joint on" aria-hidden="true"></span>${escape(o.eyebrow)}</p><h3 class="d3" id="${o.id}-title">${title(o.title)}</h3>`;
  const more = o.more ? `<a class="more" href="${o.more[1]}">${escape(o.more[0])}${icon("right")}</a>` : "";
  const kicker = o.guide
    ? `<ul class="guide">${(
        [
          ["see", "eye", "What you see", o.guide.see],
          ["try", "play", "What to try", o.guide.try],
          ["why", "bolt", "Why it matters", o.guide.why],
        ] as const
      )
        .map(([k, glyph, label, text]) => `<li class="g-${k}"><p class="micro">${icon(glyph)}${label}</p><p>${copy(text)}</p></li>`)
        .join("")}</ul>`
    : o.kicker
      ? `<p class="kicker">${copy(o.kicker)}</p>`
      : "";
  return o.layout === "split"
    ? `<section class="sec split" id="${o.id}" aria-labelledby="${o.id}-title"><div class="wrap split-grid"><div class="sec-head reveal">${head}${kicker}${more}</div><div class="sec-body">${o.body}</div></div></section>`
    : `<section class="sec" id="${o.id}" aria-labelledby="${o.id}-title"><div class="wrap"><div class="sec-head wide reveal"><div>${head}${kicker}</div>${more}</div><div class="sec-body">${o.body}</div></div></section>`;
}

/** A figure: one line that says what to do with it, the thing itself, where its contents come from, and a footnote where one helps. */
export function figure(o: {
  name: string;
  todo: string;
  kind?: Kind;
  source?: Source[];
  note?: string;
  body: string;
  className?: string;
  /**
   * Every figure prints its first state at build, so it keeps its height when its script takes over (a jump to
   * a section further down lands where it aims) and reads without scripts. Where part of one is drawn only by
   * its script, this says to a reader without scripts what turning them on adds.
   */
  noscript?: string;
}) {
  const noscript = o.noscript ? `<noscript><p class="noscript">${escape(o.noscript)}</p></noscript>` : "";
  const sources = (o.source ?? [])
    .map((s) => {
      const [label, what, href] = SOURCE[s];
      return `<a class="src" href="${href}" title="${escape(what)}"><i></i>${escape(label)}</a>`;
    })
    .join("");
  return `<figure class="fig reveal ${o.className ?? ""}" id="fig-${o.name}" data-fig="${o.name}">
<header class="fig-head"><p class="todo">${escape(o.todo)}</p><div class="fig-tags">${sources}${o.kind ? `<span class="tagged ${o.kind}">${KIND[o.kind]}</span>` : ""}</div></header>
<div class="fig-body">${o.body}${noscript}</div>${o.note ? `
<figcaption class="fig-foot">${copy(o.note)}</figcaption>` : ""}</figure>`;
}

export const seg = (name: string, label: string, options: [value: string, text: string][], on: string) =>
  `<div class="seg" role="group" aria-label="${escape(label)}" data-seg="${name}">${options
    .map(([v, text]) => `<button type="button" data-v="${escape(v)}" aria-pressed="${v === on}">${escape(text)}</button>`)
    .join("")}</div>`;

/** A labelled slider. `off` draws it dimmed, as a figure shows a control that its current mode ignores. */
export const range = (name: string, label: string, min: number, max: number, step: number, value: number, shown: string, off = false) =>
  `<label class="range${off ? " off" : ""}" data-range="${name}"><span><b>${escape(label)}</b><output aria-live="off">${escape(shown)}</output></span><input type="range" aria-label="${escape(label)}" min="${min}" max="${max}" step="${step}" value="${value}" style="--p:${((value - min) / (max - min)) * 100}%"></label>`;

export const toggle = (name: string, label: string, on = false) =>
  `<button type="button" class="toggle" data-toggle="${name}" aria-pressed="${on}"><i></i>${escape(label)}</button>`;

/** Embeds data for a figure's script in its markup, so the figure needs no second request. */
export const embed = (name: string, data: unknown) =>
  `<script type="application/json" data-embed="${name}">${JSON.stringify(data).replaceAll("<", "\\u003c")}</script>`;

const ONES = "zero one two three four five six seven eight nine ten eleven twelve thirteen fourteen fifteen sixteen seventeen eighteen nineteen".split(" ");
const TENS = "twenty thirty forty fifty sixty seventy eighty ninety".split(" ");
export function spell(n: number, capital = false) {
  const s = n < 20 ? ONES[n]! : n < 100 ? `${TENS[Math.floor(n / 10) - 2]}${n % 10 ? `-${ONES[n % 10]}` : ""}` : String(n);
  return capital ? s[0]!.toUpperCase() + s.slice(1) : s;
}
