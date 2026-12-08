/**
 * The Assign chapter's work graph, as a run of `ntm assign --watch`: two epics from NTM's own tracker, handed out
 * round by round to four panes. Every round asks NTM's Go (engine handOut: internal/worksource's eligibility, the
 * internal/assign planner fed bv's graph signals, and the files each pick reserves) which ready bead each idle pane takes; this module only
 * keeps the clock, marks the picks in progress, and closes each one when its time is up. The build runs the whole
 * default run with the same Go (src/chapters/assign.ts) and prints it; the page replays it live and compares.
 */
import type { Bead, DemoCalls } from "./lib";

export type HandIn = DemoCalls["handOut"][0];
export type HandOut = DemoCalls["handOut"][1];

/** What the scenario adds to the recorded beads: how long each takes, and the labels that show the gates. */
export interface Scenario {
  beads: Bead[];
  epics: { id: string; title: string; groups: string[][] }[];
  minutes: Record<string, number>;
  gates: string[];
  panes: { id: string; agent_type: string; pane_index: number; context_usage: number }[];
  /** How much context a pane uses up per task it finishes, as a fraction. */
  wear: number;
  start: string;
}

export interface Pane {
  id: string;
  agent_type: string;
  pane_index: number;
  context_usage: number;
  bead?: string;
  until?: number;
}
export interface Bar {
  pane: string;
  bead: string;
  from: number;
  to?: number;
}
export interface State {
  clock: number;
  beads: Bead[];
  panes: Pane[];
  approved: boolean;
  bars: Bar[];
}

/** The parts of a hand-out the figure shows, and the parts the parity check compares. */
export interface Round {
  at: number;
  closed: [pane: string, bead: string][];
  approved?: boolean;
  eligible: string[];
  held: { id: string; reasons: string[]; blocked_by?: string[] }[];
  /** parts: the planner's score components, in the order of PARTS; unblocks: how many beads finishing it makes ready. */
  picks: { pane: string; bead: string; score: number; parts: number[]; unblocks: number; paths: string[] }[];
}

/** The planner's score components (internal/assign AllocationScoreComponents), in the order the figure stacks them. */
export const PARTS = ["graph_value", "priority", "unblock_impact", "resource_fit", "capability", "fairness", "starvation_risk"] as const;

export const fresh = (sc: Scenario): State => ({
  clock: 0,
  beads: sc.beads.map((b) => ({ ...b, status: "open", assignee: undefined, labels: [...(b.labels ?? [])] })),
  panes: sc.panes.map((p) => ({ ...p })),
  approved: false,
  bars: [],
});

export const clockAt = (sc: Scenario, min: number) => new Date(Date.parse(sc.start) + min * 60_000).toISOString().replace(".000Z", "Z");
export const hhmm = (sc: Scenario, min: number) => clockAt(sc, min).slice(11, 16);

/** The hand-out NTM is asked for now: every bead as the tracker has it, and the panes, idle or busy. */
export function request(sc: Scenario, s: State): HandIn {
  return {
    beads: s.beads.map((b) => Object.fromEntries(Object.entries(b).filter(([, v]) => v !== undefined)) as unknown as Bead),
    gated_labels: sc.gates,
    agents: s.panes.map((p) => ({
      id: p.id,
      agent_type: p.agent_type,
      pane_index: p.pane_index,
      idle: !p.bead,
      context_usage: Math.round(p.context_usage * 100) / 100,
      active_assignments: p.bead ? 1 : 0,
    })),
    now: clockAt(sc, s.clock),
  };
}

/** NTM's answer, cut to what the figure draws. */
export function summarize(out: HandOut, at: number, closed: Round["closed"], approved?: boolean): Round {
  return {
    at,
    closed,
    ...(approved ? { approved } : {}),
    eligible: out.eligibility.eligible_ids,
    held: out.eligibility.excluded.map((x) => ({ id: x.id, reasons: x.reasons, ...(x.blocked_by ? { blocked_by: x.blocked_by } : {}) })),
    picks: out.plan.recommendations.map((r) => ({
      pane: r.agent_id,
      bead: r.bead_id,
      score: r.score,
      parts: PARTS.map((k) => r.score_components[k]),
      unblocks: out.graph[r.bead_id]?.unblocks_ids.length ?? 0,
      paths: out.reservations[r.bead_id]?.paths ?? [],
    })),
  };
}

/** Each pick claims its bead: in progress, assigned to the pane, until its time is up. */
export function claim(sc: Scenario, s: State, r: Round) {
  for (const p of r.picks) {
    const b = s.beads.find((x) => x.id === p.bead);
    const pane = s.panes.find((x) => x.id === p.pane);
    if (!b || !pane || pane.bead) continue;
    b.status = "in_progress";
    b.assignee = pane.id;
    pane.bead = b.id;
    pane.until = s.clock + (sc.minutes[b.id] ?? 20);
    s.bars.push({ pane: pane.id, bead: b.id, from: s.clock });
  }
}

/** Moves the clock to the next task to finish and closes it (and any finishing at the same minute). */
export function advance(sc: Scenario, s: State): Round["closed"] | undefined {
  const busy = s.panes.filter((p) => p.bead);
  if (!busy.length) return undefined;
  s.clock = Math.min(...busy.map((p) => p.until!));
  const closed: Round["closed"] = [];
  for (const p of busy) {
    if (p.until !== s.clock) continue;
    const b = s.beads.find((x) => x.id === p.bead)!;
    b.status = "closed";
    b.assignee = undefined;
    closed.push([p.id, b.id]);
    const bar = s.bars.find((x) => x.pane === p.id && x.bead === b.id && x.to === undefined);
    if (bar) bar.to = s.clock;
    p.bead = undefined;
    p.until = undefined;
    p.context_usage = Math.min(0.95, p.context_usage + sc.wear);
  }
  return closed;
}

/** A person clears the gate: the gated labels come off every bead that has one. */
export function approve(sc: Scenario, s: State) {
  s.approved = true;
  const gates = new Set(sc.gates);
  for (const b of s.beads) b.labels = (b.labels ?? []).filter((l) => !gates.has(l));
}

/** Everything that can be dispatched is closed: what is left waits for a person. */
export const settled = (s: State) => s.panes.every((p) => !p.bead);
export const remaining = (s: State) => s.beads.filter((b) => b.issue_type !== "epic" && b.status !== "closed");
