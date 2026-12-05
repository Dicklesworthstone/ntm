import { tables } from "../data";
import { blob } from "../site";
import { chapterClose, chapterOpen, copy, escape, figure, icon, section, seg, toggle, type Chapter, type ICONS } from "../parts";

export const recover: Chapter = {
  id: "recover",
  number: "06",
  label: "Durability",
  short: "Recover",
  icon: "lifebuoy",
  colour: "#f9e2af",
  title: "After a crash, *nothing runs twice by accident*.",
  thesis:
    "NTM records what it is about to do before doing it. On resume, finished work keeps its result and anything uncertain waits for a person, so a prompt is never sent twice by accident.",
  sections: [
    ["crash", "Pull the plug"],
    ["rotation", "Context rotation"],
    ["saved", "What gets saved"],
  ],
  blurb: "NTM pipelines record every side effect before they make it, so a resumed run reuses finished work and never resends a prompt whose delivery is uncertain.",
  facts: [
    ["5", "receipt kinds: prompt, command, selector, mail, reservation"],
    ["3", "resume modes: continue, restart-failed, force-iter"],
    [String(tables), "SQLite tables of runtime state"],
    ["70%", "context used before a rotation warning"],
  ],
};

/** The records NTM keeps: an icon, a colour, the command or name, what it lets you do, and what it holds. */
const KIT: [icon: keyof typeof ICONS, colour: string, name: string, what: string, keeps: string[]][] = [
  ["snapshot", "#f9e2af", "`ntm checkpoint save`", "Restore a session in place, or as a new one with `--as`. Optional AES-256-GCM at rest.", ["scrollback", "layout", "launch commands", "git patch", "assignments"]],
  ["chat", "#cba6f7", "`ntm sessions save`", "`ntm sessions resume` puts each agent back into its own conversation, and stops rather than guess.", ["working directories", "launch settings", "conversation bindings"]],
  ["handoff", "#89b4fa", "Handoffs", "The next `ntm spawn` of the session hands the latest one to the new agents before your prompt.", ["goal", "current task", "decisions", "next steps"]],
  ["receipt", "#a6e3a1", "Pipeline receipts", "Resume reuses settled steps and stops on uncertain ones; cleanup keeps any run with an open receipt.", ["prompts", "commands", "selectors", "mail", "reservations"]],
  ["chain", "#f38ba8", "Audit log", "Each entry carries the SHA-256 of the one before; `ntm audit verify` checks the chain. Tamper-evident, not signed.", ["actor", "event", "target", "prev_hash", "checksum"]],
  ["clock", "#94e2d5", "Timelines and history", "A cursor lets a dashboard or an agent ask for everything since the last event it saw.", ["session timeline", "prompt history", "attention feed"]],
];

export function renderRecover() {
  return (
    chapterOpen(recover) +
    section({
      id: "crash",
      eyebrow: "ntm pipeline resume",
      title: "Pull the plug *anywhere*. Then resume.",
      kicker:
        "Run a five-step pipeline, crash it anywhere, then resume it the way NTM does. Switch to “A retry loop” to see what a plain rerun would repeat.",
      more: ["Pipeline recovery in the README", blob("README.md#6-pipelines-templates-recipes-and-workflow-assets")],
      body: figure({
        name: "crash",
        todo: "Run it, crash it, resume it",
        kind: "example",
        source: ["pipeline"],
        room: [1000, 860, 330],
        body: `<div class="crash-controls"><div class="btnrow"><button type="button" class="btn sm go" data-act="run">${icon("play")}Run</button><button type="button" class="btn sm danger" data-act="crash" disabled>${icon("bolt")}Crash now</button><button type="button" class="btn sm" data-act="resume" disabled>${icon("redo")}Resume</button></div>${seg("who", "Who resumes", [["ntm", "NTM"], ["loop", "A retry loop"]], "ntm")}</div>
<ol class="pipe" data-pipe></ol>
<div class="report" data-report aria-live="polite"></div>`,
        note: "A worked example drawn by the page, following internal/pipeline: delivery, command, selector, mail and reservation receipts, and the `continue`, `restart-failed` and `force-iter` resume modes. An uncertain receipt is settled only by `ntm pipeline recover … --accept-delivery` (or `--accept-command`, `--accept-selector`) after a person has checked, and that records an observation without sending anything.",
      }),
    }) +
    section({
      id: "rotation",
      eyebrow: "ntm rotate context",
      title: "When context runs low, *compact first, then hand off*.",
      kicker:
        "NTM forecasts when each agent’s context runs out, tries the agent’s own compaction first, and if that isn’t enough hands the task, identity and reservations to a fresh pane.",
      more: ["Read the forecast rules", blob("docs/context-forecast.md")],
      layout: "split",
      body: figure({
        name: "rotation",
        todo: "Run a long task and watch the context meter",
        kind: "example",
        source: ["context", "rotation"],
        room: [410, 450, 470],
        body: `<div class="btnrow"><button type="button" class="btn sm go" data-act="go">${icon("play")}Run</button><button type="button" class="btn sm" data-act="reset">${icon("redo")}Reset</button>${toggle("nocompact", "Compaction doesn’t free enough")}</div>
<svg class="chart rot-art" viewBox="0 0 720 250" role="img" aria-label="Context used over time for one pane, with the warning and urgent thresholds."></svg>
<ol class="fsm" data-fsm>${["idle", "draining", "handing_off", "verifying", "active"].map((s) => `<li data-s="${s}"><code>${s}</code></li>`).join("")}</ol>
<p class="verdict-line" data-say aria-live="polite"></p>`,
        note: "Context rotation is opt-in in the config. Each phase of a rotation is journaled, so an interrupted one stops for `ntm rotate context recover … --action=accept` or `--action=abort` instead of starting again. Both panes are fenced against new work while ownership moves.",
      }),
    }) +
    section({
      id: "saved",
      eyebrow: "Durable state",
      title: "What NTM writes down *as it works*.",
      kicker: `These are the records NTM keeps, and what each one lets you get back. Its runtime store alone has ${tables} SQLite tables.`,
      body: `<div class="kit reveal">${KIT.map(
        ([ico, colour, name, what, keeps]) =>
          `<article class="kit-card" style="--k:${colour}"><div class="kit-top"><span class="kit-ico">${icon(ico)}</span><h4>${copy(name)}</h4></div><p>${copy(what)}</p><ul class="keeps" aria-label="What it keeps">${keeps.map((k) => `<li>${escape(k)}</li>`).join("")}</ul></article>`,
      ).join("")}</div>`,
    }) +
    chapterClose
  );
}
