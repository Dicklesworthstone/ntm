import { assign } from "./chapters/assign";
import { protect } from "./chapters/protect";
import { recover } from "./chapters/recover";
import { send } from "./chapters/send";
import { spawn } from "./chapters/spawn";
import { watch } from "./chapters/watch";
import { agentColour, api, facts, tables } from "./data";
import { escape, title, type Chapter } from "./parts";

/** What each stage of NTM's loop does, in a few words. */
const STAGES: [Chapter, string][] = [
  [spawn, "panes, models, identities"],
  [watch, "reads every screen"],
  [send, "delivers, then checks"],
  [assign, "picks the next task"],
  [protect, "vets every command"],
  [recover, "receipts, checkpoints"],
];

/** A small session for the diagram: six agents of five kinds, in the states NTM reads. */
const PANES: [type: string, n: number, state: "working" | "idle" | "limited"][] = [
  ["cc", 1, "working"],
  ["cc", 2, "working"],
  ["cod", 1, "idle"],
  ["gmi", 1, "working"],
  ["grok", 1, "limited"],
  ["omp", 1, "working"],
];

/** The shape of NTM: who drives it, the loop it runs, the panes it drives and what it keeps. */
export function arch() {
  const n = facts.robot.commands.length;
  return `<section class="arch-sec" id="how" aria-labelledby="how-title"><div class="wrap">
<div class="sec-head wide reveal"><div><p class="kick small"><span class="joint on" aria-hidden="true"></span>How it fits together</p>
<h2 class="d3" id="how-title">${title("NTM sits between *you and the panes*.")}</h2>
<p class="kicker">It drives each agent the way you would, by reading its screen and typing into its pane, and writes what it decides to local stores that scripts, agents and later runs can read.</p></div></div>
<div class="arch reveal">
<div class="arch-col a-drivers"><p class="micro">Who drives it</p>
<a class="node" href="#watch"><b>You</b><span><code>ntm</code> commands, the dashboard and the palette</span></a>
<a class="node" href="#robot"><b>Agents and scripts</b><span>${n} <code>--robot-*</code> commands, one JSON envelope</span></a>
<a class="node" href="#api"><b>Services</b><span>${api.operations} REST operations, SSE and WebSockets</span></a></div>
<div class="wire a-in" aria-hidden="true"><span class="lbl">commands</span><i class="line"><i class="pulse"></i></i></div>
<div class="arch-core a-core"><p class="micro">NTM · one Go binary</p><ol>${STAGES.map(
    ([c, what]) => `<li style="--chapter:${c.colour}"><a href="#${c.id}"><span class="num">${c.number}</span><b>${escape(c.short)}</b><span class="what">${escape(what)}</span></a></li>`,
  ).join("")}</ol></div>
<div class="wire a-out" aria-hidden="true"><span class="lbl">keys<small>send-keys · paste-buffer</small></span><i class="line"><i class="pulse"></i></i><i class="line back"><i class="pulse"></i></i><span class="lbl">screens<small>capture-pane</small></span></div>
<div class="arch-col a-session"><p class="micro">tmux session</p>
<div class="mini-tmux" role="img" aria-label="A tmux window with six agent panes: four working, one idle, one rate limited.">${PANES.map(
    ([t, i, st]) => `<div class="mp s-${st}" style="--agent:${agentColour[t]}"><span>${t}_${i}</span><i></i><b></b><b></b><b></b></div>`,
  ).join("")}</div>
<p class="arch-note">${facts.harnesses.length} built-in agent CLIs. Every pane stays an ordinary tmux pane: attach, zoom in and type.</p></div>
<div class="arch-stores a-stores"><p class="micro">What it keeps</p>
<a class="node" href="#saved"><b>Runtime store</b><span>SQLite, ${tables} tables: receipts, sends, approvals, history</span></a>
<a class="node" href="#graph"><b>Beads and bv</b><span>the work graph tasks are claimed from</span></a>
<a class="node" href="#locks"><b>Agent Mail</b><span>names, messages and file reservations</span></a></div>
</div></div></section>`;
}
