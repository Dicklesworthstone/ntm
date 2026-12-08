/** Helpers the figures share. */

declare const NTM_ENGINE: string;

export const calm = typeof matchMedia !== "undefined" && matchMedia("(prefers-reduced-motion: reduce)").matches;

export const $ = <T extends Element = HTMLElement>(sel: string, root: ParentNode = document) => root.querySelector<T>(sel)!;
export const $$ = <T extends Element = HTMLElement>(sel: string, root: ParentNode = document) => [...root.querySelectorAll<T>(sel)];

export const esc = (s: string) => s.replaceAll("&", "&amp;").replaceAll("<", "&lt;").replaceAll(">", "&gt;").replaceAll('"', "&quot;");

let enUS: Intl.NumberFormat | undefined;
/** A number as en-US writes it (1,234,567), as toLocaleString("en-US") does; that makes a formatter on every call,
 *  so the figures share one, made when first needed. */
export const count = (v: number) => (enUS ??= new Intl.NumberFormat("en-US")).format(v);

/**
 * Puts markup into el, unless el already holds exactly what it would make. The build prints each figure's first
 * state and the engine's answer usually matches it: writing the same nodes again costs layout and accessibility
 * work, and nothing on screen changes.
 */
export function put(el: Element, html: string) {
  const next = el.cloneNode(false) as Element;
  next.innerHTML = html;
  if (!next.isEqualNode(el)) el.replaceChildren(...next.childNodes);
}

/** Sets el's text, unless it already reads exactly that. */
export function putText(el: Element, text: string) {
  if (el.childNodes.length !== 1 || el.firstChild!.nodeType !== Node.TEXT_NODE || el.textContent !== text) el.textContent = text;
}

/** Data the build embedded beside the figure. */
export function embedded<T>(root: ParentNode, name: string): T {
  const el = root.querySelector(`script[data-embed="${name}"]`);
  if (!el) throw Error(`missing embedded data ${name}`);
  return JSON.parse(el.textContent!);
}

/** Calls back with true when the element is on screen and false when it leaves. */
export function onVisible(el: Element, cb: (visible: boolean) => void) {
  const io = new IntersectionObserver((entries) => {
    for (const e of entries) cb(e.isIntersecting);
  });
  io.observe(el);
  return () => io.disconnect();
}

/** A segmented control: calls back with the chosen value, and can be set from code. */
export function segmented(root: ParentNode, name: string, cb: (v: string) => void) {
  const seg = root.querySelector<HTMLElement>(`[data-seg="${name}"]`)!;
  const set = (v: string, fire = true) => {
    for (const b of seg.querySelectorAll<HTMLButtonElement>("button")) b.setAttribute("aria-pressed", String(b.dataset.v === v));
    if (fire) cb(v);
  };
  seg.addEventListener("click", (e) => {
    const b = (e.target as Element).closest<HTMLButtonElement>("button");
    if (b) set(b.dataset.v!);
  });
  return set;
}

/** A slider: keeps its filled track and readout in step and calls back with the value. */
export function slider(root: ParentNode, name: string, show: (v: number) => string, cb: (v: number) => void) {
  const label = root.querySelector<HTMLElement>(`[data-range="${name}"]`)!;
  const input = label.querySelector("input")!;
  const out = label.querySelector("output")!;
  const update = () => {
    const v = Number(input.value);
    const p = ((v - Number(input.min)) / (Number(input.max) - Number(input.min))) * 100;
    input.style.setProperty("--p", `${p}%`);
    out.textContent = show(v);
    cb(v);
  };
  input.addEventListener("input", update);
  return { input, update, value: () => Number(input.value) };
}

export function toggled(root: ParentNode, name: string, cb: (on: boolean) => void) {
  const b = root.querySelector<HTMLButtonElement>(`[data-toggle="${name}"]`)!;
  b.addEventListener("click", () => {
    const on = b.getAttribute("aria-pressed") !== "true";
    b.setAttribute("aria-pressed", String(on));
    cb(on);
  });
  return (on: boolean) => b.setAttribute("aria-pressed", String(on));
}

/* ---------- NTM's Go code, compiled to WebAssembly ---------- */

/** An RFC 3339 time, e.g. "2026-12-05T15:00:00Z". Every answer that depends on the time takes it from the page. */
export type Time = string;

/** A bead as NTM's tracker exports it (.beads/issues.jsonl); demos.json's epics hold real ones. */
export interface Bead {
  id: string;
  title: string;
  description?: string;
  status: string;
  issue_type: string;
  priority: number;
  labels?: string[];
  assignee?: string;
  dependencies?: { depends_on_id: string; type: string }[];
}

export type AllocationDecision = "recommend" | "alternative" | "reject" | "defer" | "no_ready_work" | "no_capacity";
export interface ScoreComponents {
  graph_value: number;
  priority: number;
  unblock_impact: number;
  resource_fit: number;
  capability: number;
  fairness: number;
  starvation_risk: number;
  total: number;
}
export interface AllocationCandidate {
  bead_id: string;
  bead_title?: string;
  priority: number;
  session: string;
  agent_id: string;
  pane_index?: number;
  agent_type: string;
  score: number;
  score_components: ScoreComponents;
  decision: AllocationDecision;
  reason_codes: string[];
  reason: string;
}
export interface Reservation {
  id: number;
  path_pattern: string;
  agent_name: string;
  exclusive: boolean;
  reason?: string;
  created_at: Time;
  expires_at: Time;
}
export interface LifecycleStep {
  op: "acquire" | "transition" | "complete" | "abort" | "fail";
  pane: string;
  owner: string;
  /** acquire: the operation id (NTM generates one when empty) and the engine's kind, e.g. "rotation". */
  op_id?: string;
  kind?: string;
  /** transition: the state to move to. */
  to?: string;
  reason?: string;
  /** fail: what was saved and how to resume. */
  checkpoint?: string;
  recovery_hint?: string;
}
export interface PaneLifecycle {
  pane: string;
  state: string;
  owner?: string;
  op_id?: string;
  kind?: string;
  failed_from?: string;
  last_checkpoint?: string;
  recovery_hint?: string;
  /** Each audited transition, "from→to". */
  history: string[];
}

/**
 * The demos' entry points (engine/wasm/api.go): for each, the input and the answer. Each call sends one JSON object
 * to the worker and resolves with the answer parsed, or rejects with the engine's message when the input cannot be used.
 */
export interface DemoCalls {
  /** internal/health's prompt, live rate-limit banner and error detectors on one pane capture, as its calibration test scores them. */
  paneHealth: [
    { capture: string; agent_type: string },
    {
      at_prompt: boolean;
      crashed: boolean;
      rate_limited: boolean;
      issues: { type: string; message: string }[];
      /** When rate limited: the provider's current error lines NTM read, the wait it states, and its reset phrase. */
      banner?: string;
      wait_seconds?: number;
      reset_hint?: string;
    },
  ];
  /** internal/worksource: which candidate beads may be dispatched now, and why each other one may not. */
  eligibility: [
    {
      beads: Bead[];
      /** Defaults to every bead given. */
      candidates?: string[];
      gated_labels?: string[];
      program_labels?: string[];
      owned_beads?: Record<string, string>;
      reserved_beads?: Record<string, string[]>;
      held_mutexes?: Record<string, string>;
      now: Time;
    },
    { eligible_ids: string[]; excluded: { id: string; reasons: string[]; blocked_by?: string[] }[]; reason_code?: string },
  ];
  /** internal/assign's planner, given ready beads and panes the way `ntm assign` builds them (internal/cli/assign.go). */
  planAllocations: [
    {
      /** unblocks_ids and pagerank: bv's graph signals, the beads each one's completion makes ready and its normalized PageRank. */
      beads: (Pick<Bead, "id" | "title" | "priority" | "labels"> & { unblocks_ids?: string[]; pagerank?: number })[];
      /** agent_type: "cc", "cod", "gmi", …; context_usage is a fraction, 0–1. */
      agents: { id: string; agent_type: string; pane_index?: number; idle: boolean; context_usage?: number; active_assignments?: number }[];
      session?: string;
      relax?: boolean;
      bv_available?: boolean;
      max_recommendations?: number;
      alternatives_per_bead?: number;
    },
    {
      schema_version: string;
      decision: AllocationDecision;
      summary: { ready_beads: number; agents: number; candidates: number; recommended: number; alternatives: number; bv_missing?: boolean; pressure_missing?: boolean };
      recommendations: (AllocationCandidate & {
        alternatives?: AllocationCandidate[];
        relaxation?: { relaxed_constraints: string[]; original_score: number; relaxed_score: number; original_threshold: number; relaxed_threshold: number };
      })[];
      unassigned_beads?: string[];
      logs: { bead_id?: string; session?: string; agent_id?: string; agent_type?: string; score_components: ScoreComponents; decision: AllocationDecision; reason_codes: string[] }[];
      warnings?: string[];
    },
  ];
  /**
   * One round of handing out work: eligibility over the beads (all candidates), the planner over the eligible ones
   * and the given panes, with bv present, and the files each recommended bead would reserve. The planner gets bv's
   * graph signals for each eligible bead, worked out from the beads given by bv's rules (engine/api bvUnblocks,
   * bvPageRank); betweenness is 0, as bv reports it for a bead that waits on nothing open.
   */
  handOut: [
    {
      beads: Bead[];
      gated_labels?: string[];
      held_mutexes?: Record<string, string>;
      agents: DemoCalls["planAllocations"][0]["agents"];
      now: Time;
    },
    {
      eligibility: DemoCalls["eligibility"][1];
      /** bv's graph signals for each eligible bead, as the planner was given them. */
      graph: Record<string, { unblocks_ids: string[]; pagerank: number }>;
      plan: DemoCalls["planAllocations"][1];
      reservations: Record<string, DemoCalls["reservationPaths"][1]>;
    },
  ];
  /** The files `ntm assign` reserves for a bead, or why it refuses the bead unclaimed (ntm#336). */
  reservationPaths: [
    { title: string; description: string },
    { paths: string[]; declares_owned: boolean; refusal?: string; refusal_code?: "owned_section_has_no_paths" | "no_reservation_paths" },
  ];
  /** internal/reservationpath: whether two reservation globs can ever name the same file. */
  globOverlap: [{ a: string; b: string }, { may_overlap: boolean }];
  /** internal/reservationpath: whether a reservation glob covers a path. */
  globMatch: [{ pattern: string; path: string }, { matches: boolean }];
  /** internal/reservationsim's risk advisor over live reservations. */
  adviseReservations: [
    {
      reservations: Reservation[];
      now: Time;
      holder_last_active?: Record<string, Time>;
      stale_in_progress_by_holder?: Record<string, boolean>;
      stale_in_progress_by_reason?: Record<string, boolean>;
      agent_mail_unavailable?: boolean;
      agent_mail_error?: string;
    },
    {
      schema_version: string;
      generated_at: Time;
      mode: string;
      agent_mail_available: boolean;
      warnings?: string[];
      recommendations: { reservation_id: number; path_pattern: string; holder: string; risk_score: number; risk: string; confidence: number; action: string; evidence: string[]; reason_codes: string[] }[];
      log_rows: { reservation_id: number; path_pattern: string; holder: string; worktree_path: string; risk_score: number; confidence: number; action: string }[];
    },
  ];
  /** internal/coordinator's wait-for-graph deadlock detector. */
  detectDeadlocks: [
    { edges: { waiter: string; holder: string; resource?: string; reason?: string; since: Time }[]; now: Time },
    {
      success: boolean;
      timestamp: string;
      cycles: { participants: string[]; resources?: string[]; reasons?: string[]; oldest_since: Time; suggestion?: string }[];
      node_count: number;
      edge_count: number;
      sources?: { name: string; available: boolean; edges?: number; error?: string }[];
      warnings?: string[];
    },
  ];
  /** internal/redaction with its default rules. start and end are byte offsets into the UTF-8 text; line and column count from 1. */
  redact: [
    { text: string; mode?: "redact" | "warn" | "block" },
    {
      mode: string;
      findings: { category: string; match: string; redacted: string; start: number; end: number; line?: number; column?: number }[];
      output: string;
      blocked: boolean;
      limit_exceeded?: boolean;
      original_length: number;
    },
  ];
  /** A robot payload in TOON, by internal/robot/toon.go, with both sides counted by internal/tokens. */
  toon: [{ json: string }, { toon: string; json_tokens: number; toon_tokens: number }];
  /** A handoff file read as NTM reads one, its quality score, and the context recovery injects into a fresh, cleared or compacted agent. */
  handoff: [
    { yaml: string; now: Time; path?: string },
    {
      valid: boolean;
      errors: { field: string; message: string }[];
      quality: { score: number; status: string; scored_at: Time; dimensions: { name: string; score: number; reasons?: string[]; hints?: string[] }[]; reasons?: string[]; hints?: string[] };
      injection: { fresh_spawn: string; after_clear: string; after_compact: string };
    },
  ];
  /** Steps replayed on a fresh internal/rotation LifecycleCoordinator, the lease that fences rotation, failover and restarts on a pane. */
  lifecycle: [
    { steps: LifecycleStep[] },
    {
      states: string[];
      /** Every [from, to] pair ValidTransition allows. */
      transitions: [string, string][];
      steps: { op: string; pane: string; owner: string; ok: boolean; error?: string; error_code?: "lease_held" | "lease_fenced" | "invalid_transition"; after?: PaneLifecycle }[];
    },
  ];
  /** Context readings, oldest first, fed one pass at a time to a fresh internal/context ExhaustionForecaster; its advisories. */
  forecast: [
    { readings: { key: string; generation: string; tokens: number; context_limit: number; observed_at: Time }[] },
    {
      forecasts: {
        key: string;
        level: "warning" | "urgent";
        observed_at: Time;
        usage: number;
        tokens: number;
        context_limit: number;
        tokens_per_minute: number;
        minutes_to_exhaustion: number;
        samples: number;
        window_minutes: number;
      }[];
    },
  ];
  /** internal/tmux: whether NTM delivers this text to this agent as one bracketed paste (true) or as typed keys. */
  pasteOrType: [{ agent_type: string; text: string }, { paste: boolean }];
  /**
   * internal/policy's verdict on a command (as check gives it), with the subcommands Check took it apart into
   * (separators, comments, nested `$(…)` and backticks) and the verdict on each; the most restrictive one wins.
   * Rules are numbered as facts.json lists them: blocked, then approval_required, then allowed; -1 is no rule.
   */
  explain: [
    { command: string },
    {
      action: "allow" | "block" | "approve";
      reason?: string;
      slb?: boolean;
      rule_index: number;
      parts: { text: string; action: "allow" | "block" | "approve" | "none"; reason?: string; rule: number; slb?: boolean }[];
    },
  ];
}
export type DemoFn = keyof DemoCalls;
const demoFns = [
  "paneHealth",
  "eligibility",
  "planAllocations",
  "handOut",
  "reservationPaths",
  "globOverlap",
  "globMatch",
  "adviseReservations",
  "detectDeadlocks",
  "redact",
  "toon",
  "handoff",
  "lifecycle",
  "forecast",
  "pasteOrType",
  "explain",
] as const satisfies readonly DemoFn[];
/** Every function the engine's worker answers. */
export type EngineFn = "check" | "parse" | DemoFn;

/**
 * check and parse return the JSON string engine/wasm/main.go returns, once the engine's worker has answered;
 * the demos' functions (DemoCalls) resolve with their answer parsed.
 */
export type Engine = {
  check(command: string): Promise<string>;
  parse(capture: string, hint: string): Promise<string>;
  /** The same calls, each answer paired with how long NTM's Go took on it, in milliseconds, timed in the worker around the call. */
  timed: {
    check(command: string): Promise<[string, number]>;
    parse(capture: string, hint: string): Promise<[string, number]>;
  } & { [F in DemoFn]: (input: DemoCalls[F][0]) => Promise<[DemoCalls[F][1], number]> };
} & { [F in DemoFn]: (input: DemoCalls[F][0]) => Promise<DemoCalls[F][1]> };

/** The inputs demos.json holds (engine/demos/main.go), each taken from NTM's repository when the site is built. */
export interface Demos {
  generator: string;
  panes: {
    source: string;
    /** internal/health/testdata/calibration: labelled captures and the verdict each must get. */
    calibration: { id: string; category: string; agent_type: string; file: string; expect: { at_prompt: boolean; rate_limited: boolean; crashed: boolean }; notes?: string; capture: string }[];
    /** internal/agent/testdata: each provider out of quota, and at work. */
    captures: { file: string; agent_type: string; capture: string }[];
  };
  /** Two epics from NTM's own tracker, each with its children and any bead they wait on, as recorded (mostly closed). */
  beads: { source: string; epics: { epic: string; title: string; beads: Bead[] }[] };
  /** The tables from internal/reservationpath's tests: the answer each pair must get. */
  reservations: { source: string; overlap: { a: string; b: string; want: boolean }[]; match: { pattern: string; path: string; want: boolean }[] };
  /** internal/redaction's tests: one input per category (built as the tests build them), text the PASSWORD rule must leave alone, and passwords it must catch. */
  redaction: { source: string; categories: { name: string; category: string; input: string }[]; not_secrets: string[]; real_passwords: string[] };
  /** Robot-output envelopes from internal/robot/testdata/token_corpus. */
  toon: { source: string; files: { file: string; text: string }[] };
  /** internal/handoff/testdata/example.yaml and testdata/handoffs. */
  handoffs: { files: { file: string; text: string }[] };
  /** The forecaster's thresholds, from internal/context DefaultPredictorConfig. */
  forecast: {
    source: string;
    window_seconds: number;
    poll_interval_seconds: number;
    min_samples: number;
    warn_usage: number;
    warn_minutes: number;
    compact_usage: number;
    compact_minutes: number;
  };
}

/** A demo answer, or the engine's message when the input could not be used ({"error": "…"} and nothing else). */
function answer(json: string) {
  const v = JSON.parse(json) as unknown;
  if (v && typeof v === "object" && Object.keys(v).length === 1 && typeof (v as { error?: unknown }).error === "string") throw Error((v as { error: string }).error);
  return v;
}

let loading: Promise<Engine> | undefined;

/**
 * Loads NTM's Go code (engine/wasm), compiled to WebAssembly, in a worker (_engine-worker.ts): starting Go takes a
 * few hundred milliseconds in one go, which on this thread would stall scrolling and input. Fails where workers or
 * WebAssembly are missing.
 */
export function engine(): Promise<Engine> {
  loading ??= new Promise((ok, fail) => {
    const worker = new Worker(NTM_ENGINE);
    const waiting = new Map<number, { ok: (answer: [string, number]) => void; fail: (err: Error) => void }>();
    let next = 0;
    const timed = (fn: EngineFn, args: string[]) =>
      new Promise<[string, number]>((ok, fail) => {
        waiting.set(++next, { ok, fail });
        worker.postMessage({ id: next, fn, args });
      });
    const call = (fn: EngineFn, args: string[]) => timed(fn, args).then(([json]) => json);
    const ready = () => {
      const t: Record<string, unknown> = {
        check: (command: string) => timed("check", [command]),
        parse: (capture: string, hint: string) => timed("parse", [capture, hint]),
      };
      const e: Record<string, unknown> = { check: (command: string) => call("check", [command]), parse: (capture: string, hint: string) => call("parse", [capture, hint]), timed: t };
      for (const fn of demoFns) {
        e[fn] = (input: unknown) => call(fn, [JSON.stringify(input)]).then(answer);
        t[fn] = (input: unknown) => timed(fn, [JSON.stringify(input)]).then(([json, ms]) => [answer(json), ms]);
      }
      return e as Engine;
    };
    worker.onmessage = ({ data }: MessageEvent<{ id?: number; ready?: true; result?: string; ms?: number; error?: string }>) => {
      const p = data.id === undefined ? undefined : waiting.get(data.id);
      if (p) {
        waiting.delete(data.id!);
        if (data.error === undefined) p.ok([data.result!, data.ms ?? 0]);
        else p.fail(Error(data.error));
      } else if (data.ready) ok(ready());
      else fail(Error(data.error));
    };
    worker.onerror = (e) => {
      const err = Error(e.message || "the engine's worker did not start");
      fail(err);
      for (const p of waiting.values()) p.fail(err);
      waiting.clear();
    };
  });
  return loading;
}

/** Shows only the answer to the newest question: an answer, or a refusal, that arrives after a newer question was asked is dropped. */
export function latest<A extends unknown[], R>(ask: (...args: A) => Promise<R>, show: (answer: R) => void, refused: (err: Error) => void = console.error) {
  let asked = 0;
  return (...args: A) => {
    const n = ++asked;
    ask(...args).then(
      (answer) => n === asked && show(answer),
      (err: Error) => n === asked && refused(err),
    );
  };
}

/** Copies text and says so on the button. */
export async function copyText(button: HTMLElement, text: string) {
  try {
    await navigator.clipboard.writeText(text);
    button.dataset.done = "";
    const label = button.querySelector("span");
    const was = label?.textContent;
    if (label) label.textContent = "Copied";
    setTimeout(() => {
      delete button.dataset.done;
      if (label && was) label.textContent = was;
    }, 1600);
  } catch {
    /* Clipboard refused (insecure context or permissions); the text stays selectable. */
  }
}
