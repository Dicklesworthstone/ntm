/**
 * The live console right under the hero: NTM's own Go code, compiled to WebAssembly, run on real inputs.
 * Each tab opens on its first sample with the answer engine/theater computed natively from the same Go when
 * the site was built (src/generated/theater.json), so the page never shows an empty box; figures/theater.ts
 * then starts the engine and replaces each answer with the one the browser computes.
 */
import { readFileSync } from "node:fs";
import { resolve } from "node:path";
import { facts } from "./data";
import { blob, tree } from "./site";
import { escape, icon, title, type ICONS } from "./parts";
import * as V from "./figures/_theater-view";

const data: V.Theater = JSON.parse(readFileSync(resolve(import.meta.dir, "generated/theater.json"), "utf8"));

interface Tab {
  id: "pane" | "assign" | "policy" | "redact" | "toon" | "locks";
  label: string;
  icon: keyof typeof ICONS;
  /** What the timing badge names. */
  runs: string;
  pkgs: [string, string][];
  blurb: string;
}

export const TABS: Tab[] = [
  {
    id: "pane",
    label: "Read a pane",
    icon: "eye",
    runs: "internal/agent + internal/health",
    pkgs: [
      ["internal/agent", tree("internal/agent")],
      ["internal/health", tree("internal/health")],
      ["internal/ratelimit", tree("internal/ratelimit")],
    ],
    blurb: "NTM reads every agent’s screen to tell working from waiting, out of quota or crashed, and finds the provider’s reset time. These are captures from its test suite. Edit one, or paste your own.",
  },
  {
    id: "assign",
    label: "Hand out work",
    icon: "graph",
    runs: "internal/worksource + internal/assign",
    pkgs: [
      ["internal/worksource", tree("internal/worksource")],
      ["internal/assign", tree("internal/assign")],
    ],
    blurb: "NTM’s own backlog, replayed: which beads may be dispatched, which idle pane takes which, and the files each pick reserves. Click a bead to close or reopen it, a pane to make it busy or idle.",
  },
  {
    id: "policy",
    label: "Guard the shell",
    icon: "shield",
    runs: "internal/policy",
    pkgs: [["internal/policy", tree("internal/policy")]],
    blurb: "Every Claude Code agent NTM launches checks its shell commands against this policy before they run. It finds a destructive command hidden in `$(…)` or after a `;` as surely as a plain one. Pick an example or type your own.",
  },
  {
    id: "redact",
    label: "Scrub secrets",
    icon: "lock",
    runs: "internal/redaction",
    pkgs: [["internal/redaction", tree("internal/redaction")]],
    blurb: "The scanner NTM runs over text it sends, saves or serves. The standard safety profile flags keys, tokens, passwords and connection strings, `safe` redacts them, as here, and `paranoid` blocks the send. Look-alikes pass. The values are internal/redaction’s own test cases.",
  },
  {
    id: "toon",
    label: "Talk in TOON",
    icon: "robot",
    runs: "internal/robot · toon.go",
    pkgs: [
      ["toon.go", blob("internal/robot/toon.go")],
      ["internal/tokens", tree("internal/tokens")],
    ],
    blurb: "Agents read NTM’s robot output. `--robot-format=toon` says the same thing in fewer tokens. These are real envelopes from its token corpus; edit the JSON and watch the count.",
  },
  {
    id: "locks",
    label: "Reservations",
    icon: "chain",
    runs: "internal/reservationpath",
    pkgs: [
      ["internal/reservationpath", tree("internal/reservationpath")],
      ["deadlock.go", blob("internal/coordinator/deadlock.go")],
    ],
    blurb: "Whether two agents’ file reservations can ever name the same file, decided pattern against pattern, and agents waiting on each other in a circle, as `ntm locks list --check-deadlocks` finds them.",
  },
];

const md = (s: string) => escape(s).replace(/`(.+?)`/g, "<code>$1</code>");

const chips = <S extends { id: string; label: string }>(list: S[], name = "sample") =>
  `<div class="th-chips" role="group" aria-label="Samples">${list.map((s, i) => `<button type="button" class="th-chip" data-${name}="${escape(s.id)}" aria-pressed="${i === 0}">${escape(s.label)}</button>`).join("")}</div>`;

const head = (label: string, extra = "") => `<div class="th-ph"><p class="micro">${label}</p>${extra}</div>`;
const timing = (t: string, key = "") => `<p class="th-time" data-time${key ? `="${key}"` : ""}><i aria-hidden="true"></i><span>${escape(t)}</span><span data-ms>printed at build</span></p>`;
const diag = (input: string, extra: string) =>
  `<div class="th-diag" data-diag><p>Input <b data-size>${V.bytes(input)}</b> · <b data-lines>${V.lines(input)}</b></p>${extra}<p class="th-parity" data-parity>Printed at build by the same Go</p></div>`;

const textarea = (label: string, value: string, rows: number) =>
  `<textarea class="th-text" data-input rows="${rows}" spellcheck="false" autocapitalize="off" autocomplete="off" aria-label="${escape(label)}">${escape(value)}</textarea>`;

const AGENTS: [string, string][] = [
  ["cc", "Claude Code"],
  ["cod", "Codex"],
  ["gmi", "Gemini"],
  ["omp", "Oh My Pi"],
  ["oc", "OpenCode"],
];

function body(t: Tab) {
  switch (t.id) {
    case "pane": {
      const s = data.pane[0]!;
      const select = `<label class="th-sel"><span class="micro">Agent</span><select data-agent aria-label="Agent">${AGENTS.map(([v, n]) => `<option value="${v}"${v === s.input.agent_type ? " selected" : ""}>${n}</option>`).join("")}</select></label>`;
      return `${chips(data.pane)}<div class="th-grid"><div class="th-in">${head("Pane capture", `<code class="th-note" data-note>${escape(s.note ?? "")}</code>${select}`)}${textarea("Pane capture", s.input.capture, 12)}</div>
<div class="th-out">${head("NTM’s reading", timing(t.runs))}<div class="th-res" data-result aria-live="polite">${V.paneResult(s.output)}</div></div></div>${diag(s.input.capture, "<p>Calls <b>parse</b> + <b>paneHealth</b></p>")}`;
    }
    case "assign": {
      const s = data.assign[0]!;
      return `${chips(data.assign)}<div class="th-grid wide-in"><div class="th-in">${head("The beads", `<code class="th-note" data-note>${escape(s.note ?? "")}</code>`)}<div class="as-in" data-board>${V.handInput(s.input, s.output)}</div></div>
<div class="th-out">${head("The hand-out", timing(t.runs))}<div class="th-res" data-result aria-live="polite">${V.handResult(s.input, s.output)}</div></div></div>${diag(JSON.stringify(s.input), "<p>Calls <b>handOut</b>: eligibility, planner, reservations</p>")}`;
    }
    case "policy": {
      const s = data.policy[0]!;
      const count = (a: string) => facts.policy.rules.filter((r) => r.action === a).length;
      const rules = `<dl class="pv-counts"><div><dt>Blocked</dt><dd>${count("block")}</dd><p>command patterns</p></div><div><dt>Need approval</dt><dd>${count("approve")}</dd><p>before they run</p></div><div><dt>Allowed</dt><dd>${count("allow")}</dd><p>safe forms, explicitly</p></div></dl>`;
      return `${chips(data.policy)}<div class="th-grid"><div class="th-in">${head("The command an agent runs")}<label class="th-cmd"><span aria-hidden="true">$</span><input type="text" data-input value="${escape(s.input.command)}" spellcheck="false" autocapitalize="off" autocomplete="off" aria-label="Shell command"></label>${rules}</div>
<div class="th-out">${head("NTM’s verdict", timing(t.runs))}<div class="th-res" data-result aria-live="polite">${V.policyResult(s.output, s.input.command)}</div></div></div>${diag(s.input.command, "<p>Calls <b>check</b></p>")}`;
    }
    case "redact": {
      const s = data.redact[0]!;
      const modes = `<div class="th-seg" role="group" aria-label="Redaction mode">${[
        ["warn", "Warn"],
        ["redact", "Redact"],
        ["block", "Block"],
      ]
        .map(([v, l]) => `<button type="button" data-mode="${v}" aria-pressed="${v === "redact"}">${l}</button>`)
        .join("")}</div>`;
      return `${chips(data.redact)}<div class="th-grid"><div class="th-in">${head("Text leaving a pane", modes)}${textarea("Text to scrub", s.input.text, 11)}</div>
<div class="th-out">${head("What NTM lets through", timing(t.runs))}<div class="th-res" data-result aria-live="polite">${V.redactResult(s.output)}</div></div></div>${diag(s.input.text, "<p>Calls <b>redact</b></p>")}`;
    }
    case "toon": {
      const s = data.toon[0]!;
      return `${chips(data.toon)}<div class="th-grid"><div class="th-in">${head("Robot output, JSON", `<code class="th-note" data-note>${escape(s.note ?? "")}</code>`)}${textarea("Robot output as JSON", s.input.json, 14)}</div>
<div class="th-out">${head("The same, in TOON", timing(t.runs))}<div class="th-res" data-result aria-live="polite">${V.toonResult(s.output)}</div></div></div>${diag(s.input.json, "<p>Calls <b>toon</b></p>")}`;
    }
    case "locks": {
      const o = data.overlap[0]!;
      const d = data.deadlock[0]!;
      return `<div class="th-grid"><div class="th-out lk" data-part="overlap">${head("Two reservations", timing("internal/reservationpath", "overlap"))}${chips(data.overlap, "overlap")}
<div class="lk-pair"><label><span class="micro">Agent A holds</span><input type="text" data-a value="${escape(o.input.a)}" spellcheck="false" autocapitalize="off" autocomplete="off" aria-label="Agent A's reservation pattern"></label><label><span class="micro">Agent B asks for</span><input type="text" data-b value="${escape(o.input.b)}" spellcheck="false" autocapitalize="off" autocomplete="off" aria-label="Agent B's reservation pattern"></label></div>
<div class="th-res" data-result="overlap" aria-live="polite">${V.overlapResult(o.output, o.want)}</div></div>
<div class="th-out lk" data-part="deadlock">${head("Who waits for whom", timing("coordinator · deadlock.go", "deadlock"))}${chips(data.deadlock, "deadlock")}
<div class="dl" data-board>${V.deadInput(d.input, d.output)}</div><div class="th-res" data-result="deadlock" aria-live="polite">${V.deadResult(d.output)}</div></div></div>${diag(o.input.a + o.input.b, "<p>Calls <b>globOverlap</b> + <b>detectDeadlocks</b></p>")}`;
    }
  }
}

export const theater = () => `<section class="th-sec" id="live" aria-labelledby="live-title"><div class="wrap">
<div class="sec-head wide reveal"><div><p class="kick small"><span class="joint on" aria-hidden="true"></span>Live · Go compiled to WebAssembly</p>
<h2 class="d2" id="live-title">${title("NTM’s own Go code, *running in your browser*.")}</h2>
<p class="kicker">The same packages the <code>ntm</code> binary is built from, compiled to WebAssembly and answering live in this tab. The samples come from NTM’s repository: pane captures from its tests, its own task backlog, its policy presets and its robot output. Pick one, or type your own.</p></div></div>
<div class="th" id="fig-theater" data-fig="theater">
<div class="th-bar"><p class="th-dots" aria-hidden="true"><i></i><i></i><i></i></p><p class="th-name">ntm · live engine</p><p class="th-tags"><span>Go → WebAssembly</span><span>Web Worker</span><span>Same input, same answer</span></p><p class="th-live" data-live><i aria-hidden="true"></i><span>Answers printed at build</span></p></div>
<div class="th-tabs" role="tablist" aria-label="What to run">${TABS.map((t, i) => `<button type="button" role="tab" class="th-tab" id="th-tab-${t.id}" data-tab="${t.id}" aria-controls="th-${t.id}" aria-selected="${i === 0}" tabindex="${i === 0 ? 0 : -1}">${icon(t.icon)}<span>${escape(t.label)}</span></button>`).join("")}</div>
${TABS.map(
  (t, i) => `<div class="th-panel" id="th-${t.id}" role="tabpanel" aria-labelledby="th-tab-${t.id}" data-panel="${t.id}"${i === 0 ? " data-on" : ""}>
<div class="th-intro"><h3 class="th-title">${escape(t.label)}</h3><p class="th-blurb">${md(t.blurb)}</p><p class="th-pkgs">${t.pkgs.map(([l, h]) => `<a class="src" href="${h}"><i></i>${escape(l)}</a>`).join("")}</p></div>
${body(t)}</div>`,
).join("")}
</div></div></section>`;
