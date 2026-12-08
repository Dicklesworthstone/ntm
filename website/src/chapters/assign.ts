import { readFileSync } from "node:fs";
import { join } from "node:path";
import { agentColour, repoRoot } from "../data";
import demos from "../generated/demos.json";
import type { Bead, Demos } from "../figures/lib";
import { graphSvg, historyItem, lanesSvg, roundView, scoreKey, type Work } from "../figures/graph";
import { actionsHtml, adviceInput, at, boardView, type Lease, type Printed, type Scene } from "../figures/locks";
import * as R from "../figures/_work-run";
import { blob } from "../site";
import { chapterClose, chapterOpen, embed, figure, icon, section, toggle, type Chapter } from "../parts";
import { go } from "./_go-at-build";
import { foot, timing } from "./_live";

/* ---------- Read from NTM's source ---------- */

/** internal/bv/bv.go defaultOperatorGatedLabels: the labels that keep a bead for a person. */
const gates = (() => {
  const src = readFileSync(join(repoRoot, "internal/bv/bv.go"), "utf8");
  const body = src.match(/var defaultOperatorGatedLabels = \[\]string\{([^}]*)\}/)?.[1];
  const labels = [...(body ?? "").matchAll(/"([^"]+)"/g)].map((m) => m[1]!);
  if (!labels.includes("human-gated")) throw Error("internal/bv/bv.go: defaultOperatorGatedLabels not found");
  return labels;
})();

/** internal/assign/allocation.go allocationTotalScore: how much each score component weighs. */
const weights = (() => {
  const src = readFileSync(join(repoRoot, "internal/assign/allocation.go"), "utf8");
  const body = src.match(/func allocationTotalScore\([^)]*\) float64 \{([\s\S]*?)\n\}/)?.[1] ?? "";
  const found = new Map([...body.matchAll(/c\.(\w+)\*(\d*\.\d+)/g)].map((m) => [m[1]!, Number(m[2])]));
  const named: Record<(typeof R.PARTS)[number], [string, string]> = {
    graph_value: ["GraphValue", "Graph value"],
    priority: ["Priority", "Priority"],
    unblock_impact: ["UnblockImpact", "Unblocks"],
    resource_fit: ["ResourceFit", "Room in the pane"],
    capability: ["Capability", "Fit for the agent"],
    fairness: ["Fairness", "Fairness"],
    starvation_risk: ["StarvationRisk", "Starvation"],
  };
  const out = R.PARTS.map((k) => {
    const [field, label] = named[k];
    const w = found.get(field);
    if (w === undefined) throw Error(`internal/assign/allocation.go: no weight for ${field}`);
    return [k, label, w] as [string, string, number];
  });
  if (Math.abs(out.reduce((s, [, , w]) => s + w, 0) - 1) > 1e-9) throw Error("allocationTotalScore weights no longer sum to 1");
  return out;
})();

/* ---------- The work graph: a run of `ntm assign --watch` over two of NTM's own epics ---------- */

const D = demos as unknown as Demos;
const GATED = "bd-hh0ac.6.2";
const MUTEX = ["bd-349x", "bd-hh0ac.6.1"];
const beads: Bead[] = D.beads.epics.flatMap((e) =>
  e.beads.map((b) => ({
    ...b,
    labels: [...(b.labels ?? []), ...(b.id === GATED ? ["human-gated"] : []), ...(MUTEX.includes(b.id) ? ["mutex:config"] : [])],
  })),
);
/** Each epic's beads in dependency order: a group is beads that wait on the same ones, drawn side by side. */
function groups(epic: string): string[][] {
  const mine = beads.filter((b) => b.id !== epic && (b.dependencies ?? []).some((d) => d.type === "parent-child" && d.depends_on_id === epic));
  const ids = new Set(mine.map((b) => b.id));
  const deps = (b: Bead) => (b.dependencies ?? []).filter((d) => d.type === "blocks" && ids.has(d.depends_on_id)).map((d) => d.depends_on_id);
  const depth = new Map<string, number>();
  const d = (id: string): number => {
    if (!depth.has(id)) {
      depth.set(id, 0);
      const ds = deps(mine.find((b) => b.id === id)!);
      depth.set(id, ds.length ? 1 + Math.max(...ds.map(d)) : 0);
    }
    return depth.get(id)!;
  };
  const out: string[][] = [];
  for (const b of mine) (out[d(b.id)] ??= []).push(b.id);
  return out.map((g) => g.sort((a, b) => a.localeCompare(b, "en", { numeric: true })));
}
const sc: R.Scenario = {
  beads,
  epics: D.beads.epics.map((e) => ({ id: e.epic, title: e.title, groups: groups(e.epic) })),
  // How long each task takes, in minutes: made up for the example.
  minutes: { "bd-2o8r": 15, "bd-349x": 15, "bd-1nna": 25, "bd-2c8y": 35, "bd-oqlqm": 20, "bd-1iku5": 25, "bd-hh0ac.6.1": 30, "bd-hh0ac.6.2": 15, "bd-hh0ac.6.3": 10, "bd-hh0ac.6.4": 15, "bd-hh0ac.6.5": 10, "bd-hh0ac.6.6": 20, "bd-hh0ac.6.7": 15 },
  gates,
  panes: [
    { id: "cc_1", agent_type: "cc", pane_index: 1, context_usage: 0.18 },
    { id: "cc_2", agent_type: "cc", pane_index: 2, context_usage: 0.34 },
    { id: "cod_1", agent_type: "cod", pane_index: 3, context_usage: 0.12 },
    { id: "gmi_1", agent_type: "gmi", pane_index: 4, context_usage: 0.4 },
  ],
  wear: 0.12,
  start: "2026-12-05T15:00:00Z",
};

/** The default run, start to finish, each round answered by NTM's Go now, as the page will ask it again. */
const work: Work = (() => {
  const s = R.fresh(sc);
  const rounds: R.Round[] = [];
  let closed: R.Round["closed"] | undefined = [];
  while (closed) {
    const r = R.summarize(go("handOut", R.request(sc, s)), s.clock, closed);
    rounds.push(r);
    R.claim(sc, s, r);
    closed = R.advance(sc, s);
  }
  // The section says the score weighs what a task unblocks: the first round must show it.
  const first = rounds[0]!.picks;
  const design = first.find((p) => p.bead === "bd-hh0ac.6.1");
  if (!design || design.unblocks !== 6 || !first.some((p) => p.bead === "bd-2o8r" && p.unblocks === 3))
    throw Error("build: the work graph's first round no longer shows what bd-hh0ac.6.1 and bd-2o8r unblock");
  return { sc, rounds, weights };
})();
const firstState = (() => {
  const s = R.fresh(sc);
  R.claim(sc, s, work.rounds[0]!);
  return s;
})();
const colours = agentColour;

const graphFigure = () => {
  // Both layouts, wide and narrow: CSS shows the one that fits the figure, so it keeps its height when the page takes over.
  const layouts = (["wide", "narrow"] as const).map((k) => [k, graphSvg(sc, firstState, work.rounds[0], colours, k === "narrow")] as const);
  const lanes = (["wide", "narrow"] as const).map((k) => [k, lanesSvg(sc, firstState, colours, work.rounds.at(-1)!.at, k === "narrow")] as const);
  return figure({
    name: "graph",
    todo: "Play the run, or step through it one hand-out at a time",
    kind: "live",
    source: ["bv", "worksource", "assign"],
    body: `<div class="wg">
<div class="wg-bar"><div class="btnrow"><button type="button" class="btn sm go playbtn" data-act="play" aria-pressed="false"><span class="when-off">${icon("play")}Play</span><span class="when-on">${icon("pause")}Pause</span><span class="when-done">${icon("check")}Done</span></button><button type="button" class="btn sm" data-act="step">${icon("step")}Step</button><button type="button" class="btn sm" data-act="reset">${icon("redo")}Reset</button></div>
<p class="wg-clock"><span class="micro">Session clock</span><b data-clock>${R.hhmm(sc, 0)}</b></p>
<button type="button" class="btn sm ghost" data-act="approve" disabled>${icon("check")}Approve <code>${GATED}</code></button></div>
${layouts
  .map(([k, g]) => `<svg class="wg-graph" data-layout="${k}" viewBox="${g.viewBox}" role="img" aria-label="The beads of two epics from NTM's tracker, joined by what each waits for, coloured by state, with the pane working on each.">${g.inner}</svg>`)
  .join("")}
<ul class="legend wg-legend"><li class="k-ready">ready</li><li class="k-work">in progress</li><li class="k-done">closed</li><li class="k-blocked">waits for another</li><li class="k-gated">gated for a person</li><li class="k-mutex">mutex held</li></ul>
<div class="wg-lane-box"><p class="micro">Who worked on what</p>${lanes
  .map(([k, l]) => `<svg class="wg-lanes" data-layout="${k}" viewBox="${l.viewBox}" role="img" aria-label="One lane per pane, with a bar for each bead it worked on.">${l.inner}</svg>`)
  .join("")}</div>
<div class="wg-grid">
<div class="wg-round"><div class="lv-head">${timing("worksource + assign · handOut")}</div><div data-round aria-live="polite">${roundView(work, firstState, work.rounds[0]!, 0)}</div></div>
<div class="wg-left"><p class="micro">How the planner scores a pick</p>${scoreKey(work)}<p class="micro">Rounds, newest first</p><ol class="wg-events events" data-events aria-live="polite">${historyItem(sc, work.rounds[0]!)}</ol></div>
</div>
${foot({ tab: ["assign", "Hand out one round yourself in the live console"] })}
</div>${embed("work", work)}${embed("colours", colours)}`,
    note: `Two epics from NTM’s own tracker, \`bd-3s2f\` and \`bd-hh0ac.6\`, reopened. For the example, \`${GATED}\` is labelled \`human-gated\`, the two config tasks share \`mutex:config\`, and each task’s length is made up. Every pick, score and hold is NTM’s. The graph signals NTM takes from bv, what each ready task unblocks and its PageRank, are computed the way bv computes them, over these two epics; betweenness is 0 for ready work, as in bv. The score weights are read from \`allocationTotalScore\`.`,
  });
};

/* ---------- Reservations: leases, the guard, the risk advisor, wait cycles ---------- */

const START = "2026-12-05T15:00:00Z";
const scene: Scene = {
  start: START,
  leases: [
    { id: 41, holder: "BlueLake", pane: "cc_1", pattern: "internal/webhook/**", exclusive: true, bead: "bd-1nna", created: -25, expires: 35 },
    { id: 42, holder: "GreenCastle", pane: "cc_2", pattern: "internal/config/webhooks.go", exclusive: true, bead: "bd-349x", created: -43, expires: 17 },
    { id: 43, holder: "RedStone", pane: "cod_1", pattern: "docs/**", exclusive: true, created: -140, expires: 40 },
    { id: 44, holder: "AmberRiver", pane: "gmi_1", pattern: "internal/webhook/README.md", exclusive: false, created: -10, expires: 20 },
  ] satisfies Lease[],
  quiet: { RedStone: -70 },
  colours: { cc_1: colours.cc!, cc_2: colours.cc!, cod_1: colours.cod!, gmi_1: colours.gmi! },
  file: "internal/webhook/sender.go",
  edges: [
    { waiter: "BlueLake", holder: "RedStone", resource: "docs/**", reason: "wants docs/webhooks.md", since: "" },
    { waiter: "RedStone", holder: "BlueLake", resource: "internal/webhook/**", reason: "wants internal/webhook/sender.go", since: "" },
  ],
};
for (const e of scene.edges) e.since = at(scene, -6);
const printed: Printed = {
  advice: go("adviseReservations", adviceInput(scene, scene.leases, 0, false)),
  match: Object.fromEntries(scene.leases.map((l) => [`${l.pattern}\n${scene.file}`, go("globMatch", { pattern: l.pattern, path: scene.file }).matches])),
  dead: go("detectDeadlocks", { edges: scene.edges, now: START }),
};

const locksFigure = () =>
  figure({
    name: "locks",
    todo: "Commit, let time pass, or force a release",
    kind: "live",
    source: ["guards", "reservations", "advisor", "deadlock"],
    body: `<div class="lk2">
<div class="lv-head"><p class="micro"><code>ntm locks advise payments</code> · <b data-clock>15:00</b></p>${timing("reservationsim · adviseReservations")}</div>
<div data-board aria-live="polite">${boardView(scene, scene.leases, 0, printed.advice)}</div>
<div class="lk-acts" data-actions>${actionsHtml(scene)}</div>
<div class="lk-row"><div class="toggles">${toggle("down", "Agent Mail goes down")}${toggle("strict", "NTM_GUARD_STRICT=1", true)}</div><button type="button" class="btn sm ghost" data-a="reset">${icon("redo")}Start over</button></div>
<pre class="well log" data-log aria-live="polite"><span class="note">${scene.leases.length} reservations in payments at 15:00. Commit, let time pass, or force a release.</span></pre>
${foot({ tab: ["locks", "Test two patterns in the live console"] })}
</div>${embed("scene", scene)}${embed("printed", printed)}`,
    note: "The guard’s messages follow `guards_check.go`.",
  });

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
    [String(weights.length), "weighted parts in every pick’s score"],
    [String(gates.length), "built-in labels that keep work for a person"],
    ["1 h", "reservation leases, renewed 15 minutes early"],
  ],
};

export function renderAssign() {
  return (
    chapterOpen(assign) +
    section({
      id: "graph",
      eyebrow: "ntm assign --watch",
      title: "Every idle pane gets its next task, *round by round*.",
      guide: {
        see: "Two epics from NTM’s own tracker, handed to four panes by NTM’s planner: who takes what, when, and why the rest waits.",
        try: "Step, or press Play: each time a task closes, NTM is asked again. Approve the gated task and the run goes somewhere the build never printed.",
        why: "Epics are never dispatched, gated work waits for a person, and tasks that share a `mutex:` label never run at once. Each pick’s score weighs how much the task unblocks and where it sits in the dependency graph, alongside priority, fit, room and fairness.",
      },
      more: ["Assignment in the README", blob("README.md#3-work-graph-triage-and-assignment")],
      body: graphFigure(),
    }) +
    section({
      id: "locks",
      eyebrow: "Agent Mail reservations",
      title: "Two agents, one file, *one owner*.",
      guide: {
        see: "Four reservations in one session: each lease’s hour, its holder, and the risk score `ntm locks advise` gives it.",
        try: "Commit as GreenCastle, let fifteen minutes pass, or set two agents waiting on each other.",
        why: "The pre-commit guard refuses a commit into someone else’s reservation and names the holder. Leases renew while the task is open and free themselves when it closes.",
      },
      more: ["Read guards_check.go", blob("internal/cli/guards_check.go")],
      body: locksFigure(),
    }) +
    chapterClose
  );
}
