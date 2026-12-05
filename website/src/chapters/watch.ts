import { facts, fixtureCount, presets } from "../data";
import { RECOMMEND } from "../figures/_recommend";
import { blob } from "../site";
import { chapterClose, chapterOpen, embed, escape, figure, section, type Chapter } from "../parts";

export const watch: Chapter = {
  id: "watch",
  number: "02",
  label: "Pane state",
  short: "Watch",
  icon: "eye",
  colour: "#89dceb",
  title: "NTM reads each pane *the way you would*.",
  thesis:
    "Agent CLIs have no API for their state, so NTM reads their screens: a spinner means working, a quiet composer means idle, a quota notice means rate limited. Assignment, restarts and rotation act on what it reads.",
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

const STATE = (r: { working: boolean; idle: boolean; rate_limited: boolean; error: boolean }) =>
  r.rate_limited ? ["limited", "Rate limited"] : r.error ? ["error", "Error"] : r.working ? ["working", "Working"] : r.idle ? ["idle", "Idle"] : ["unknown", "Unknown"];


const parserFigure = () => {
  const first = facts.readings[0]!;
  const [cls, label] = STATE(first);
  const options = facts.readings
    .map((r, i) => `<option value="${i}">${escape(presets.fixtures[i]?.label ?? r.file)}</option>`)
    .join("");
  return figure({
    name: "parser",
    todo: "Pick a screen, then edit it and watch the reading change",
    kind: "live",
    source: ["parser", "fixtures"],
    room: [900, 640, 560],
    body: `<div class="parser">
<div class="parser-in"><label class="field"><span>Screen</span><select data-fixture>${options}</select></label>
<label class="field grow"><span>Pane capture <small data-file>${escape(first.file)}</small></span><textarea class="capture" spellcheck="false" autocomplete="off" autocapitalize="off" rows="14" data-capture>${escape(first.capture)}</textarea></label></div>
<div class="parser-out" aria-live="polite"><p class="micro">NTM reads</p>
<p class="state-big s-${cls}" data-state>${label}</p>
<p class="rec"><code data-rec>${escape(first.recommendation)}</code></p><p class="rec-text" data-rec-text>${escape(RECOMMEND[first.recommendation] ?? "")}</p>
<div class="conf"><span>Confidence</span><b data-conf>${first.confidence.toFixed(2)}</b><i><i data-conf-bar style="width:${first.confidence * 100}%"></i></i></div>
<dl class="facts-list"><div><dt>Parsed as</dt><dd><code data-type>${escape(first.type)}</code></dd></div><div><dt>Context left</dt><dd data-ctx>${first.context_remaining !== undefined ? `${first.context_remaining}%` : "not shown on screen"}</dd></div><div><dt>Evidence</dt><dd data-evidence>${escape([...(first.work_indicators ?? []), ...(first.limit_indicators ?? [])].join(" · ") || "none matched")}</dd></div></dl>
<p class="engine-line" data-engine>Verdict computed by internal/agent when this page was built</p></div>
</div>${embed("readings", facts.readings.map((r) => ({ ...r, capture: undefined })))}${embed("captures", facts.readings.map((r) => r.capture))}`,
    note: "The screens are captures from NTM's parser tests (internal/agent/testdata); the Oh My Pi ones were taken from a live omp v18.2.3 session. The pane's agent type is passed as a hint, as NTM does when it knows what it launched. The recommendation follows a fixed order: rate limited first, then error, then working, then idle.",
  });
};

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

export function renderWatch() {
  return (
    chapterOpen(watch) +
    section({
      id: "parser",
      eyebrow: "The parser",
      title: "Paste a screen and *see what NTM decides*.",
      kicker:
        "This is NTM’s own `internal/agent` parser, compiled to WebAssembly and running in this tab. Delete the spinner line and a working agent goes idle; type “You’ve hit your limit” and it is rate limited.",
      more: ["Read parser.go", blob("internal/agent/parser.go")],
      body: parserFigure(),
    }) +
    section({
      id: "dashboard",
      eyebrow: "Operator views",
      title: "A dashboard to watch, *a palette to steer*.",
      kicker:
        "`ntm dashboard` shows every pane, its context, the ready work, alerts and locks on one screen. `ntm palette` sends a saved prompt to all agents, one type or chosen panes with a single key, and `ntm web` serves the same view in a browser.",
      more: ["The palette's prompt file", blob("command_palette.md")],
      body:
        figure({
          name: "dashboard",
          todo: "The terminal dashboard, on a seven-pane session",
          kind: "shot",
          className: "shot-fig",
          body: `<div class="shot-frame"><span class="scroll-hint" aria-hidden="true">Scroll →</span><div class="shot" tabindex="0" role="region" aria-label="Dashboard screenshot, scrollable sideways"><img src="/media/dashboard.webp" width="3300" height="1051" loading="lazy" decoding="async" alt="NTM's terminal dashboard in its six-panel layout: a list of seven panes (a user pane, three Claude Code, two Codex and one Gemini) with three working; details for a Claude Code pane with its context usage and recent output; the Beads pipeline with two ready tasks, one in progress, two blocked and 3,350 closed; active alerts and attention items, both clear; and a sidebar with file locks, network activity and estimated cost."></div></div><p class="shot-link"><a class="txt" href="/media/dashboard.webp">Open the screenshot at full size</a> (3300 × 1051)</p>`,
          note: "Captured in December 2026 from the current source: `ntm dashboard` on a terminal wide enough for its six-panel layout, watching a live session of three Claude Code, two Codex and one Gemini agent answering questions about NTM's code in a copy of its repository. The Beads panel is NTM's own backlog. Rendered by a real terminal emulator (vhs) in the dashboard's default Catppuccin Mocha theme.",
        }) +
        `<div class="keys reveal"><p class="micro">ntm palette · who receives the prompt</p><ul>${KEYS.map(([k, v]) => `<li><kbd>${k}</kbd>${escape(v)}</li>`).join("")}</ul></div>`,
    }) +
    chapterClose
  );
}
