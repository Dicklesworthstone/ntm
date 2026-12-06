/**
 * What the Protect, Recover and Automate chapters take from engine/chapters (src/generated/chapters.json): the
 * inputs their figures open on and NTM's answer to each, computed natively from the same Go the browser runs, so
 * each figure prints a real answer before the engine starts. Also the marks a live answer wears, as in the live
 * console: a timing badge that reads "printed at build" until the browser's own answer replaces it, and a line
 * that says whether that answer matches the printed one.
 */
import { readFileSync } from "node:fs";
import { resolve } from "node:path";
import type { DemoCalls } from "../figures/lib";
import { escape, icon } from "../parts";

const path = resolve(import.meta.dir, "../generated/chapters.json");
const read = () => {
  try {
    return readFileSync(path, "utf8");
  } catch {
    throw Error(`${path} is missing: run \`bun run engine\` first.`);
  }
};

export interface Sample<I, O> {
  id: string;
  label: string;
  note?: string;
  input: I;
  output: O;
}
export interface Climb {
  key: string;
  generation: string;
  context_limit: number;
  start_tokens: number;
  start: string;
  step_seconds: number;
  span_minutes: number;
  stop_at: number;
  rate: number;
  min_rate: number;
  max_rate: number;
  rate_step: number;
  /** The rotation threshold the figure sets, and where usage lands after compaction, strong or weak. */
  threshold: number;
  compact_to: number;
  weak_to: number;
  /** The replacement pane a hand-off starts, and its usage at its first reading. */
  next_key: string;
  next_generation: string;
  next_start: number;
}
export interface Snapshot {
  file: string;
  sessions: number;
  agents: number;
  json: string;
  toon: string;
  markdown: string;
  json_tokens: number;
  toon_tokens: number;
  markdown_tokens: number;
}
export interface Corpus {
  envelopes: number;
  toon_encodable: number;
  toon_json: number;
  toon_tokens: number;
  toon_floor: number;
  snapshots: number;
  md_json: number;
  md_tokens: number;
  md_floor: number;
}
type Call<F extends keyof DemoCalls> = Sample<DemoCalls[F][0], DemoCalls[F][1]>;
export interface Chapters {
  generator: string;
  handoff: { samples: Call<"handoff">[]; ages: { id: string; label: string; minutes: number }[]; no_date: string };
  lifecycle: Call<"lifecycle">[];
  /** The default climb, once with compaction that works ("compact") and once with weak compaction and a hand-off ("rotate"). */
  forecast: { climb: Climb; samples: Call<"forecast">[] };
  explain: Call<"explain">[];
  /** A prompt to a non-Claude pane, line by line; command is what NTM hands to dcg from that line, if anything. */
  dcg: { prompt: string; lines: { text: string; command?: string }[] };
  encodings: { source: string; corpus: Corpus; snapshots: Snapshot[] };
}

export const live: Chapters = JSON.parse(read());

/** The badge on a live answer: what runs, and how long NTM's Go took on it once the browser has answered. */
export const timing = (runs: string, key = "") =>
  `<p class="th-time" data-time${key ? `="${key}"` : ""}><i aria-hidden="true"></i><span>${escape(runs)}</span><span data-ms>printed at build</span></p>`;

/** The line under a live figure that says whether the browser's answer is the one printed at build. */
export const parity = () => `<p class="th-parity lv-parity" data-parity>Printed at build by the same Go</p>`;

/** A link to one tab of the live console under the hero: #live, with that tab selected once the console is up. */
export const tryLive = (tab: string, text = "Try it in the live console") =>
  `<a class="lv-try" href="#live" data-live-tab="${escape(tab)}">${icon("bolt")}<span>${escape(text)}</span>${icon("right")}</a>`;
