import { blob } from "../site";
import { chapterClose, chapterOpen, figure, section, toggle, type Chapter } from "../parts";
import { icon } from "../parts";

export const assign: Chapter = {
  id: "assign",
  number: "04",
  label: "Work and files",
  short: "Assign",
  icon: "graph",
  colour: "#fab387",
  title: "Agents take their next task from the *graph*.",
  thesis:
    "With Beads (`br`), an issue tracker that keeps tasks and their dependencies in the repo, NTM picks each idle agent’s next task, claims it atomically, reserves its files and sends it to the pane.",
  sections: [
    ["graph", "The work graph"],
    ["locks", "File reservations"],
  ],
  blurb: "NTM hands idle agents the next task from a Beads dependency graph, claims it atomically, and keeps agents off each other's files with reservations and a commit guard.",
  facts: [
    ["1", "SQLite transaction per claim, gates checked inside it"],
    ["5", "strategies: balanced, speed, quality, dependency, round-robin"],
    ["8", "built-in labels that keep work for a person"],
    ["1 h", "reservation leases, renewed 15 minutes early"],
  ],
};

export function renderAssign() {
  return (
    chapterOpen(assign) +
    section({
      id: "graph",
      eyebrow: "ntm assign --watch --strategy=dependency",
      title: "Idle agents get the task that *unblocks most*.",
      guide: {
        see: "A dependency graph of twelve tasks, coloured by state, with the agent working on each.",
        try: "Press play, and each idle agent gets the ready task that unblocks the most.",
        why: "`human-gated` work waits for a person, epics are never dispatched, and tasks sharing a `mutex:` label never run together.",
      },
      more: ["Assignment in the README", blob("README.md#3-work-graph-triage-and-assignment")],
      body: figure({
        name: "graph",
        todo: "Play, or step through it one assignment at a time",
        kind: "example",
        source: ["bv"],
        room: [1175, 880, 630],
        body: `<div class="graph-controls"><div class="btnrow"><button type="button" class="btn sm go playbtn" data-act="play" aria-pressed="false"><span class="when-off">${icon("play")}Play</span><span class="when-on">${icon("pause")}Pause</span><span class="when-done">${icon("check")}Done</span></button><button type="button" class="btn sm" data-act="step">${icon("step")}Step</button><button type="button" class="btn sm" data-act="reset">${icon("redo")}Reset</button></div><button type="button" class="btn sm ghost" data-act="approve" disabled>${icon("check")}Approve the vendor choice</button></div>
<div class="graph-wrap"><svg class="chart graph-art" viewBox="0 0 760 360" role="img" aria-label="A dependency graph of twelve tasks, coloured by state, with the agent working on each."></svg>
<div class="graph-side"><ul class="agents-now" data-agents></ul><ol class="events" data-events aria-live="polite"></ol></div></div>
<ul class="legend"><li class="k-ready">ready</li><li class="k-work">in progress</li><li class="k-done">closed</li><li class="k-blocked">waiting on a dependency</li><li class="k-gated">gated for a person</li></ul>`,
        note: "Ranking from `bv --robot-plan`. Eight gate labels are built in, `human-gated` among them; projects add their own, and the built-ins always apply.",
      }),
    }) +
    section({
      id: "locks",
      eyebrow: "Agent Mail reservations",
      title: "Two agents, one file, *one owner*.",
      kicker:
        "Agents reserve paths through [[Agent Mail]] before editing, and NTM keeps the leases alive. The pre-commit guard refuses a commit that touches someone else’s reservation and names the holder.",
      more: ["Read guards_check.go", blob("internal/cli/guards_check.go")],
      layout: "split",
      body: figure({
        name: "locks",
        todo: "Play out a conflict, one step at a time",
        kind: "example",
        source: ["guards"],
        room: [960, 670, 675],
        body: `<div class="locks">
<ul class="tree" data-tree></ul>
<div class="presets" role="group" aria-label="What happens next" data-actions></div>
<div class="toggles">${toggle("down", "Agent Mail goes down")}${toggle("strict", "NTM_GUARD_STRICT=1", true)}</div>
<pre class="well log" data-log aria-live="polite"></pre></div>`,
        note: "Guard output quoted from guards_check.go. Leases run an hour and renew 15 minutes early while the task is open.",
      }),
    }) +
    chapterClose
  );
}
