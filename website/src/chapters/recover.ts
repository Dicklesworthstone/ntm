import { tables } from "../data";
import { blob, tree } from "../site";
import { chapterClose, chapterOpen, copy, embed, escape, figure, icon, range, section, seg, toggle, type Chapter, type ICONS } from "../parts";
import * as H from "../figures/_handoff-view";
import * as R from "../figures/_rotation-view";
import { live, parity, timing } from "./_live";

const states = live.lifecycle[0]!.output.states;

export const recover: Chapter = {
  id: "recover",
  number: "06",
  label: "Durability",
  short: "Recover",
  icon: "lifebuoy",
  colour: "#f9e2af",
  title: "After a crash, nothing runs *twice* by accident.",
  thesis:
    "NTM records what it is about to do before doing it. On resume, finished work keeps its result and NTM never guesses about the rest, so a prompt is never sent twice by accident.",
  sections: [
    ["crash", "Pull the plug"],
    ["rotation", "Context rotation"],
    ["handoff", "The handoff prompt"],
    ["saved", "What gets saved"],
  ],
  blurb: "NTM pipelines record every side effect before they make it, so a resumed run reuses finished work and never resends a prompt whose delivery is uncertain.",
  facts: [
    ["5", "receipt kinds: prompt, command, selector, mail, reservation"],
    ["3", "resume modes: continue, restart-failed, force-iter"],
    [String(tables), "SQLite tables of runtime state"],
    [String(states.length), "pane states that rotation, failover and restarts share"],
  ],
};

/** The records NTM keeps: an icon, a colour, the command or name, what it lets you do, and what it holds. */
const KIT: [icon: keyof typeof ICONS, colour: string, name: string, what: string, keeps: string[]][] = [
  ["snapshot", "#f9e2af", "`ntm checkpoint save`", "Restore a session in place, or as a new one with `--as`. Optional AES-256-GCM at rest.", ["scrollback", "layout", "launch commands", "git patch", "assignments"]],
  ["chat", "#cba6f7", "`ntm sessions save`", "`ntm sessions resume` puts each agent back into its own conversation, and stops rather than guess.", ["working directories", "launch settings", "conversation bindings"]],
  ["handoff", "#89b4fa", "Handoffs", "The next `ntm spawn` of the session hands the latest one to the new agents before your prompt.", ["goal", "current task", "decisions", "next steps"]],
  ["receipt", "#a6e3a1", "Pipeline receipts", "Resume reuses settled steps and stops on uncertain ones; cleanup keeps any run with an open receipt.", ["prompts", "commands", "selectors", "mail", "reservations"]],
  ["chain", "#f38ba8", "Audit log", "Hash-chained and tamper-evident: each entry carries the SHA-256 of the one before, and `ntm audit verify` checks the chain.", ["actor", "event", "target", "prev_hash", "checksum"]],
  ["clock", "#94e2d5", "Timelines and history", "A cursor lets a dashboard or an agent ask for everything since the last event it saw.", ["session timeline", "prompt history", "attention feed"]],
];

function rotationFigure() {
  const c = live.forecast.climb;
  const scen = (id: string) => live.lifecycle.find((s) => s.id === id)!;
  const main = ["idle", "draining", "handing_off", "verifying", "active"].filter((s) => states.includes(s));
  const rest = states.filter((s) => !main.includes(s));
  // The figure opens drawn: the default climb, its advisories, and the lease story it ends in, as printed at build.
  const s = R.series(c, c.rate, false);
  const fc = live.forecast.samples.find((x) => x.id === "compact")!.output;
  const lease = scen("compact");
  const last = lease.output.steps.length - 1;
  const { now, seen } = R.where(lease.output, last);
  const state = (st: string, side = false) => `<li data-s="${st}" class="${[side ? "side" : "", st === now ? "now" : seen.has(st) ? "past" : ""].filter(Boolean).join(" ")}"><code>${st}</code></li>`;
  return figure({
    name: "rotation",
    todo: "Set the climb, then run it: the forecaster warns, and the rotation holds the lease",
    kind: "live",
    source: ["context", "rotation"],
    body: `<div class="rz">
<div class="rz-bar"><div class="btnrow"><button type="button" class="btn sm go" data-act="go">${icon("play")}Run</button><button type="button" class="btn sm" data-act="reset">${icon("redo")}Reset</button>${toggle("nocompact", "Go all the way to a hand-off")}</div>${range("rate", "Context climbs at", c.min_rate, c.max_rate, c.rate_step, c.rate, `${c.rate.toLocaleString("en-US")} tok/min`)}</div>
<div class="rz-panel"><div class="lv-head rz-ph"><p class="micro">Pane <code>${escape(c.key)}</code> · context used, a reading every ${c.step_seconds} s</p>${timing("internal/context · forecast", "forecast")}</div>
${(["wide", "narrow"] as const).map((f) => `<svg class="chart rz-art ${f}" data-frame="${f}" viewBox="0 0 ${R.FRAMES[f].W} ${R.FRAMES[f].H}" role="img" aria-label="Context used over time for one pane, with the forecaster's advisories, its usage gates, and the rotation threshold.">${R.chart(c, s, fc, R.FRAMES[f])}</svg>`).join("")}
<ol class="rz-ads" data-ads aria-label="The forecaster's advisories">${R.advisories(s, fc)}</ol></div>
<div class="rz-panel rz-lease"><div class="lv-head rz-ph"><p class="micro">Pane <code>${escape(c.key)}</code> · lifecycle lease</p>${timing("internal/rotation · fsm.go", "lease")}</div>
<div class="rz-lgrid"><div class="rz-lside"><ol class="rz-fsm" aria-label="Pane lifecycle states">${main.map((st) => state(st)).join("")}${rest.map((st) => state(st, true)).join("")}</ol>
<p class="rz-note">Context rotation, account failover and auth restarts each take this lease before they touch a pane. While one holds it, the others are refused, and no step may skip a state.</p>
<div class="rz-scen"><p class="micro">Replay a lease story</p><div class="presets" role="group" aria-label="Lease stories">${live.lifecycle.map((s) => `<button type="button" class="tag" data-scen="${s.id}" aria-pressed="${s.id === "compact"}" title="${escape(s.note ?? "")}">${escape(s.label)}</button>`).join("")}</div></div></div>
<ol class="rz-log" data-log aria-live="polite" aria-label="Lease steps, as NTM answered them">${R.steps(lease.input.steps, lease.output, last)}</ol></div></div>
<p class="verdict-line rz-say" data-say aria-live="polite">Press Run to replay the climb: each advisory as the forecaster raised it, then the rotation, step by step.</p>
<div class="lv-foot">${parity()}<p class="rz-legend"><span class="k g1">pane ${escape(c.key)}</span><span class="k g2">replacement ${escape(c.next_key)}</span><span class="k thr">rotation threshold</span></p></div>
</div>${embed("climb", c)}${embed("forecasts", { compact: live.forecast.samples.find((s) => s.id === "compact")!.output, rotate: live.forecast.samples.find((s) => s.id === "rotate")!.output })}${embed("scenarios", ["rotate", "compact", "crash", "skip"].map(scen))}`,
    note: "Forecasts are advisories in the attention feed: they never compact, interrupt or replace a pane. Past `[rotation] usage_percent_threshold` (off until you set it) NTM queues a rotation for `ntm rotate context confirm`, or runs it at once with `auto_confirm`; `ntm rotate context manual` starts one by hand. Every phase is journaled: an interrupted rotation waits for `ntm rotate context recover`.",
  });
}

function handoffFigure() {
  const samples = live.handoff.samples;
  const first = samples[0]!;
  const o = first.output;
  return figure({
    name: "handoff",
    todo: "Edit the handoff and read the prompt the next agent gets",
    kind: "live",
    body: `<div class="ho">
<div class="ho-top"><div class="presets" role="group" aria-label="Handoff files">${samples.map((s, i) => `<button type="button" class="tag" data-sample="${s.id}" aria-pressed="${i === 0}">${escape(s.label)}</button>`).join("")}</div><p class="ho-src">${[
      ["internal/handoff", tree("internal/handoff")],
      ["internal/recovery", tree("internal/recovery")],
    ]
      .map(([l, h]) => `<a class="src" href="${h}"><i></i>${l}</a>`)
      .join("")}</p></div>
<div class="ho-grid">
<div class="ho-in"><div class="ho-ph"><p class="micro">The handoff an agent wrote</p><code class="th-note" data-note>${escape(first.note ?? "")}</code></div><textarea class="ho-yaml" data-yaml rows="22" spellcheck="false" autocapitalize="off" autocomplete="off" aria-label="Handoff YAML">${escape(first.input.yaml)}</textarea></div>
<div class="ho-out"><div class="ho-ph lv-head"><p class="micro">What a fresh agent receives</p>${timing("internal/recovery")}</div><pre class="ho-prompt" data-prompt aria-live="polite">${H.prompt(o.injection.fresh_spawn)}</pre><p class="ho-size"><span data-bytes>${H.bytes(o.injection.fresh_spawn).toLocaleString("en-US")} of 2,000 bytes</span> · the handoff’s share of a recovery prompt</p></div>
</div>
<div class="ho-q"><div class="ho-qhead"><p class="micro">The validator and the quality score</p><div class="ho-age"><span class="micro">Read it</span><div class="seg" role="group" aria-label="When the next agent reads it">${live.handoff.ages.map((a, i) => `<button type="button" data-age="${a.id}" aria-pressed="${i === 0}">${escape(a.label)}</button>`).join("")}</div></div></div>
<div class="ho-qgrid"><div class="ho-quality" data-quality aria-live="polite">${H.quality(o)}</div><div class="ho-vcol"><div class="ho-valid" data-valid>${H.validity(o)}</div><p class="ho-checks"><span class="micro">The validator checks</span>${["goal", "now", "session", "date", "status", "outcome", "agent_type", "tokens_used", "tokens_max", "tokens_pct"].map((f) => `<code>${f}</code>`).join("")}</p><p class="ho-dims">Quality averages four scores: what the handoff covers, how recently it was written, whether its next step is actionable, and whether its files, beads, threads and author can be traced.</p></div></div></div>
<div class="lv-foot">${parity()}</div>
</div>${embed("handoffs", samples)}${embed("ages", live.handoff.ages)}${embed("nodate", live.handoff.no_date)}`,
    note: "`ntm handoff create` writes the file with its score. The next `ntm spawn` of the session finds the latest one and puts this text at the top of each new agent’s recovery prompt, ahead of the beads, reservations and messages it also restores.",
  });
}

export function renderRecover() {
  return (
    chapterOpen(recover) +
    section({
      id: "crash",
      eyebrow: "ntm pipeline resume",
      title: "Pull the plug *anywhere*. Then resume.",
      guide: {
        see: "A five-step pipeline in which each step records its intent before it acts, the way NTM’s pipelines do.",
        try: "Run it, crash it anywhere, then resume it. Switch to “A retry loop” to see what a plain rerun would repeat.",
        why: "Resume reuses finished work and holds any unconfirmed send until you check it.",
      },
      more: ["Pipeline recovery in the README", blob("README.md#6-pipelines-templates-recipes-and-workflow-assets")],
      body: figure({
        name: "crash",
        todo: "Run it, crash it, resume it",
        kind: "example",
        source: ["pipeline"],
        room: [1000, 860, 380],
        body: `<div class="crash-controls"><div class="btnrow"><button type="button" class="btn sm go" data-act="run">${icon("play")}Run</button><button type="button" class="btn sm danger" data-act="crash" disabled>${icon("bolt")}Crash now</button><button type="button" class="btn sm" data-act="resume" disabled>${icon("redo")}Resume</button></div>${seg("who", "Who resumes", [["ntm", "NTM"], ["loop", "A retry loop"]], "ntm")}</div>
<ol class="pipe" data-pipe></ol>
<div class="report" data-report aria-live="polite"></div>`,
        note: "Settle a held step with one command after a look: `ntm pipeline recover … --accept-delivery` records what you saw and sends nothing.",
      }),
    }) +
    section({
      id: "rotation",
      eyebrow: "ntm rotate context",
      title: "Warn early. Then rotate *under a lease*.",
      guide: {
        see: "NTM’s context forecaster and pane lifecycle coordinator, compiled to WebAssembly, on a simulated pane whose context climbs steadily: every advisory, state and refusal is their answer.",
        try: "Drag the climb rate and watch the warnings move. Run it, then switch on the hand-off. Replay a failover that collides, or a crash mid-handoff.",
        why: "Warnings come while there’s time to act, and one lease per pane keeps rotation, account failover and auth restarts from colliding.",
      },
      more: ["Read the forecast rules", blob("docs/context-forecast.md")],
      body: rotationFigure(),
    }) +
    section({
      id: "handoff",
      eyebrow: "ntm handoff create",
      title: "The handoff becomes the next agent’s *first prompt*.",
      guide: {
        see: "NTM’s handoff reader, validator and quality scorer, and its recovery formatter, compiled to WebAssembly, reading `example.yaml` from the handoff package’s test data.",
        try: "Edit the YAML: delete the `now:` line, empty the `next:` list, or read it a month later. The prompt and the score answer as you type.",
        why: "A fresh agent starts with the immediate task, the last goal, the next steps and the key decisions, within a 500-token budget.",
      },
      more: ["Read the formatter", blob("internal/recovery/handoff_formatter.go")],
      body: handoffFigure(),
    }) +
    section({
      id: "saved",
      eyebrow: "Durable state",
      title: "What NTM *writes down* as it works.",
      kicker: `These are the records NTM keeps, and what each one lets you get back. Its runtime store alone has ${tables} SQLite tables.`,
      body: `<div class="kit reveal">${KIT.map(
        ([ico, colour, name, what, keeps]) =>
          `<article class="kit-card" style="--k:${colour}"><div class="kit-top"><span class="kit-ico">${icon(ico)}</span><h4>${copy(name)}</h4></div><p>${copy(what)}</p><ul class="keeps" aria-label="What it keeps">${keeps.map((k) => `<li>${escape(k)}</li>`).join("")}</ul></article>`,
      ).join("")}</div>`,
    }) +
    chapterClose
  );
}
