import { facts, fixtureCount, presets } from "../data";
import demos from "../generated/demos.json";
import type { Demos } from "../figures/lib";
import { RECOMMEND } from "../figures/_recommend";
import { filmstrip, readingView, type Capture, type Frame, type Health, type Reading } from "../figures/parser";
import { blob, tree } from "../site";
import { chapterClose, chapterOpen, embed, escape, figure, icon, section, type Chapter } from "../parts";
import { go, parseAtBuild } from "./_go-at-build";

export const watch: Chapter = {
  id: "watch",
  number: "02",
  label: "Pane state",
  short: "Watch",
  icon: "eye",
  colour: "#89dceb",
  title: "NTM reads each pane the way *you would*.",
  thesis:
    "NTM reads every agent’s screen the way you would: a spinner means working, a quiet composer means idle, a quota notice means rate limited. Assignment, restarts and rotation act on what it reads.",
  sections: [
    ["parser", "Read a pane"],
    ["dashboard", "Dashboard and palette"],
  ],
  blurb: "NTM captures every agent's pane and reads its state from the screen: working, idle, rate limited or failed, with a confidence and a recommendation.",
  facts: [
    ["5", "states: working, idle, rate limited, error, unknown"],
    [String(Object.keys(RECOMMEND).length), "recommendations, from `DO_NOT_INTERRUPT` to `SAFE_TO_RESTART`"],
    [String(fixtureCount), "pane captures in the parser’s test suite"],
    ["0–1", "confidence attached to every reading"],
  ],
};

/* ---------- The parser: every capture read at build by the same Go the page runs ---------- */

const D = demos as unknown as Demos;
const CALIBRATION: Record<string, string> = {
  "idle-cc-prompt-only": "Claude Code, bare prompt",
  "crash-unrecovered-go-panic": "Claude Code, Go panic",
  "recovered-prompt-after-panic": "Claude Code, panic then a prompt",
  "ratelimit-cc-explicit": "Claude Code, 60 s limit",
  "stale-panic-recovered-then-busy": "Claude Code, busy under an old panic",
};
const read = (label: string, file: string, hint: string, capture: string): Capture => ({
  label,
  file,
  hint,
  capture,
  parse: parseAtBuild(capture, hint) as unknown as Reading,
  health: go("paneHealth", { capture, agent_type: hint }) as Health,
});
const items: Capture[] = [
  ...facts.readings.map((r, i) => read(presets.fixtures[i]?.label ?? r.file, r.file, r.hint, r.capture)),
  ...D.panes.calibration.map((c) => read(CALIBRATION[c.id] ?? c.id, `health/…/${c.file}`, c.agent_type, c.capture)),
];
const at = (file: string) => {
  const i = items.findIndex((c) => c.file.endsWith(file));
  if (i < 0) throw Error(`watch: no capture ${file}`);
  return i;
};
/** One Claude Code pane's afternoon, told with captures from NTM's test suites. */
const frames: Frame[] = [
  { item: at("claude_working_monitor.txt"), caption: "Mid-turn" },
  { item: at("cc_idle.txt"), caption: "Turn done" },
  { item: at("cc_ratelimit.txt"), caption: "Out of quota" },
  { item: at("stale/panic-recovered-then-busy.txt"), caption: "Old panic above" },
  { item: at("recovered/prompt-after-panic.txt"), caption: "Panic, then a prompt" },
  { item: at("crashes/unrecovered-go-panic.txt"), caption: "Crashed" },
];

const parserFigure = () => {
  const first = items[frames[0]!.item]!;
  const options = items.map((c, i) => `<option value="${i}"${i === frames[0]!.item ? " selected" : ""}>${escape(c.label)}</option>`).join("");
  return figure({
    name: "parser",
    todo: "Pick a moment in the pane’s day, then edit the screen",
    kind: "live",
    source: ["parser", "fixtures"],
    room: [1725, 1571, 1000],
    body: `<div class="rp">
<div class="rp-strip"><p class="micro">One Claude Code pane, six screens from NTM’s tests</p><ol class="frames" data-strip>${filmstrip(items, frames, 0)}</ol></div>
<div class="parser">
<div class="parser-in"><label class="field"><span>Load any test capture</span><select data-fixture>${options}</select></label>
<label class="field grow"><span>Pane capture <small data-file>${escape(first.file)}</small></span><textarea class="capture" spellcheck="false" autocomplete="off" autocapitalize="off" rows="15" data-capture>${escape(first.capture)}</textarea></label></div>
<div class="parser-out" aria-live="polite" data-out>${readingView(first.parse, first.health)}</div>
</div>
<p class="gx-foot"><span class="gx-time" data-engine><i aria-hidden="true"></i><span>agent + health · parse, paneHealth</span><span data-ms>printed at build</span></span><span class="gx-parity" data-parity>Printed at build by the same Go</span><span class="gx-pkgs"><a class="src" href="${tree("internal/agent")}"><i></i>internal/agent</a><a class="src" href="${tree("internal/health")}"><i></i>internal/health</a></span><a class="gx-try" href="#live" data-live-tab="pane">${icon("bolt")}<span>Compare other agents in the live console</span>${icon("right")}</a></p>
</div>${embed("captures", items)}${embed("frames", frames)}`,
    note: "Captures from NTM’s parser tests and internal/health’s calibration set, Oh My Pi’s from a live omp v18.2.3 session. The ladder is the order `GetRecommendation` checks the flags in.",
  });
};

/* ---------- The dashboard, with its parts numbered ---------- */

/** Where each part sits on media/dashboard.webp, as a share of its width and height, and what it shows. */
const SPOTS: [x: number, y: number, title: string, text: string][] = [
  [11, 33.5, "Every pane", "Seven panes, three working and four idle, each tagged with its agent type."],
  [34, 49, "Context per pane", "Tokens used against the window, green under 40%, then blue, yellow and red."],
  [59.5, 29, "The work graph", "Ready, in progress, blocked, and NTM’s own 3,350 closed tasks."],
  [69.2, 33, "Alerts and attention", "Both clear: nothing stuck, nothing waiting on you."],
  [93.3, 31, "File locks", "The Agent Mail reservations in force; none at this moment."],
  [96.6, 73.3, "Estimated cost", "Spend per agent, as the session runs."],
  [9.6, 87.4, "Actions", "`F6` opens the palette; `s` sends to the selected pane."],
];

const KEYS: [string, string][] = [
  ["1", "all agents"],
  ["2", "Claude"],
  ["3", "Codex"],
  ["4", "Gemini"],
  ["5", "Antigravity"],
  ["6", "pick panes"],
  ["7", "Oh My Pi"],
  ["8", "Grok"],
  ["9", "OpenCode"],
  ["0", "Pi"],
];
const md = (s: string) => escape(s).replace(/`(.+?)`/g, "<kbd>$1</kbd>");

export function renderWatch() {
  return (
    chapterOpen(watch) +
    section({
      id: "parser",
      eyebrow: "The parser",
      title: "Watch NTM read one pane *all afternoon*.",
      guide: {
        see: "Six real screens from one kind of pane, each read by NTM’s own `internal/agent` and `internal/health`, compiled to WebAssembly and running in this tab.",
        try: "Step along the filmstrip: a crash outranks the work still on screen, and a rate limit names its reset. Then edit the screen and watch the ladder move.",
        why: "The first flag on the ladder decides whether NTM may type into the pane, restart it, rotate it or hand it new work.",
      },
      more: ["Read parser.go", blob("internal/agent/parser.go")],
      body: parserFigure(),
    }) +
    section({
      id: "dashboard",
      eyebrow: "Operator views",
      title: "A dashboard to watch, a palette to *steer*.",
      kicker: "`ntm dashboard` puts the whole session on one screen; `ntm web` serves the same view in a browser.",
      more: ["The palette's prompt file", blob("command_palette.md")],
      body:
        figure({
          name: "dashboard",
          todo: "The terminal dashboard, on a seven-pane session",
          kind: "shot",
          className: "shot-fig",
          body: `<div class="shot-frame"><span class="scroll-hint" aria-hidden="true">Scroll →</span><div class="shot" tabindex="0" role="region" aria-label="Dashboard screenshot, scrollable sideways"><div class="hs-canvas"><img src="/media/dashboard.webp" width="3300" height="1051" loading="lazy" decoding="async" alt="NTM's terminal dashboard in its six-panel layout: a list of seven panes (a user pane, three Claude Code, two Codex and one Gemini) with three working; details for a Claude Code pane with its context usage and recent output; the Beads pipeline with two ready tasks, one in progress, two blocked and 3,350 closed; active alerts and attention items, both clear; and a sidebar with file locks, network activity and estimated cost.">${SPOTS.map(([x, y], i) => `<span class="hs" style="left:${x}%;top:${y}%" data-spot="${i}" aria-hidden="true">${i + 1}</span>`).join("")}</div></div></div>
<ol class="hs-key">${SPOTS.map(([, , t, d], i) => `<li><button type="button" data-goto="${i}"><span class="hs-n">${i + 1}</span><b>${escape(t)}</b><span>${md(d)}</span></button></li>`).join("")}</ol>
<p class="shot-link"><a class="txt" href="/media/dashboard.webp">Open the screenshot at full size</a> (3300 × 1051)</p>`,
          note: "The real `ntm dashboard` on a live session of three Claude Code, two Codex and one Gemini agent, working in a copy of NTM’s repo.",
        }) +
        `<div class="keys reveal"><p class="micro">ntm palette · who receives the prompt</p><ul>${KEYS.map(([k, v]) => `<li><kbd>${k}</kbd>${escape(v)}</li>`).join("")}</ul></div>`,
    }) +
    chapterClose
  );
}
