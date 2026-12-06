/**
 * Every number and registry the site shows, read from the NTM repository when the site is built:
 * VERSION, docs/openapi.json, git, CHANGELOG.md and the Go sources, plus src/generated/facts.json,
 * which engine/facts writes by calling NTM's own packages. Nothing here is typed in by hand. The
 * answers a figure prints from NTM's engine come from chapters/_go-at-build.ts instead.
 */
import { existsSync, readFileSync, readdirSync } from "node:fs";
import { join, resolve } from "node:path";
import presets from "./presets.json";

export const repoRoot = resolve(import.meta.dir, "../..");
const read = (p: string) => readFileSync(join(repoRoot, p), "utf8");
const git = (...args: string[]) => {
  const r = Bun.spawnSync(["git", ...args], { cwd: repoRoot });
  if (r.exitCode !== 0) throw Error(`git ${args.join(" ")}: ${r.stderr.toString()}`);
  return r.stdout.toString().trim();
};

/* ---------- From the Go engine ---------- */
const factsPath = resolve(import.meta.dir, "generated/facts.json");
if (!existsSync(factsPath)) throw Error(`${factsPath} is missing: run \`bun run engine\` first.`);

export interface Harness {
  Type: string;
  Aliases: string[];
  DisplayName: string;
  ShortBadge: string;
  Provider: string;
  CAAMTool: string;
  NeedsDoubleEnter: boolean;
  GracefulExit: string;
  SupportsBuiltinCompact: boolean;
  BuiltinCompactCommand: string;
  SupportsHistoryClear: boolean;
  HistoryClearCommand: string;
  ComposerGated: boolean;
  DefaultContextWindow: number;
  SupportsAutomatedDelivery: boolean;
  SupportsAutomatedRelaunch: boolean;
}
export interface RobotParam {
  name: string;
  flag: string;
  type: string;
  required: boolean;
  description: string;
}
export interface RobotCommand {
  name: string;
  flag: string;
  category: string;
  summary?: string;
  description?: string;
  parameters?: RobotParam[];
  examples?: string[];
  schema_id?: string;
  output_formats?: string[];
}
export interface Mode {
  id: string;
  code: string;
  name: string;
  category: string;
  letter: string;
  tier: string;
  short: string;
}
export interface Preset {
  name: string;
  display_name: string;
  description: string;
  modes: string[];
  strategy: string;
}
interface Facts {
  policy: { rules: { action: string; reason: string; slb?: boolean }[] };
  robot: { categories: string[]; commands: RobotCommand[] };
  harnesses: Harness[];
  modes: { categories: string[]; modes: Mode[]; presets: Preset[] };
  commands: { top_level: number; total: number; names: string[] };
  /** A prompt to a non-Claude pane, line by line; command is what NTM hands to dcg from that line, if anything. */
  dcg: { prompt: string; lines: { text: string; command?: string }[] };
  /** The token corpus: what its two floor tests measure, and the snapshots the Automate chapter shows as markdown. */
  encodings: {
    source: string;
    corpus: { envelopes: number; toon_encodable: number; toon_json: number; toon_tokens: number; toon_floor: number; snapshots: number; md_json: number; md_tokens: number; md_floor: number };
    snapshots: { file: string; sessions: number; agents: number; json: string; markdown: string; markdown_tokens: number }[];
  };
}
export const facts: Facts = JSON.parse(readFileSync(factsPath, "utf8"));

/* ---------- From the repository ---------- */
export const version = read("VERSION").trim();
export const goVersion = `${read("go.mod").match(/^go (\d+\.\d+(?:\.\d+)?)/m)![1]}+`;

const openapi = JSON.parse(read("docs/openapi.json"));
const METHODS = ["get", "post", "put", "patch", "delete"] as const;
const tagCounts = new Map<string, number>();
const methodCounts: Record<string, number> = {};
let operations = 0;
for (const item of Object.values(openapi.paths as Record<string, Record<string, { tags?: string[] }>>)) {
  for (const m of METHODS) {
    const op = item[m];
    if (!op) continue;
    operations++;
    methodCounts[m] = (methodCounts[m] ?? 0) + 1;
    for (const t of op.tags ?? ["untagged"]) tagCounts.set(t, (tagCounts.get(t) ?? 0) + 1);
  }
}
export const api = {
  openapi: openapi.openapi as string,
  paths: Object.keys(openapi.paths).length,
  operations,
  methods: methodCounts,
  schemas: Object.keys(openapi.components?.schemas ?? {}).length,
  tags: [...tagCounts].sort((a, b) => b[1] - a[1]),
};

/** Lines of Go, tracked files only, raw `wc -l` style counts (comments and blank lines included). */
function goLines() {
  let code = 0;
  let tests = 0;
  let testFiles = 0;
  let codeFiles = 0;
  let testFuncs = 0;
  for (const f of git("ls-files", "*.go").split("\n")) {
    if (!f || f.startsWith("third_party/") || f.startsWith("website/")) continue;
    const text = read(f);
    const lines = text.split("\n").length - (text.endsWith("\n") ? 1 : 0);
    if (f.endsWith("_test.go")) {
      tests += lines;
      testFiles++;
      testFuncs += (text.match(/^func Test[A-Z_]\w*\(/gm) ?? []).length;
    } else {
      code += lines;
      codeFiles++;
    }
  }
  return { code, tests, testFiles, codeFiles, testFuncs };
}
export const lines = goLines();

export const packages = readdirSync(join(repoRoot, "internal"), { withFileTypes: true }).filter((d) => d.isDirectory()).length;

/** Pane captures the parser's tests read (internal/agent/testdata). */
export const fixtureCount = readdirSync(join(repoRoot, "internal/agent/testdata")).filter((f) => f.endsWith(".txt")).length;

/** Releases per calendar month, oldest first, from CHANGELOG.md. */
export const releasesByMonth = () => {
  const counts = new Map<string, number>();
  for (const r of history.releases) counts.set(r.date.slice(0, 7), (counts.get(r.date.slice(0, 7)) ?? 0) + 1);
  const months = [...counts.keys()].sort();
  const out: [month: string, n: number][] = [];
  if (!months.length) return out;
  let [y, m] = months[0]!.split("-").map(Number) as [number, number];
  const [ly, lm] = months.at(-1)!.split("-").map(Number) as [number, number];
  while (y < ly || (y === ly && m <= lm)) {
    const key = `${y}-${String(m).padStart(2, "0")}`;
    out.push([key, counts.get(key) ?? 0]);
    m++;
    if (m > 12) {
      m = 1;
      y++;
    }
  }
  return out;
};

export const history = (() => {
  const commits = Number(git("rev-list", "--count", "HEAD"));
  const releases = [...read("CHANGELOG.md").matchAll(/^## \[v?(\d+\.\d+\.\d+)\] -{1,2} (\d{4}-\d{2}-\d{2})/gm)].map((m) => ({
    version: m[1]!,
    date: m[2]!,
  }));
  const commit = git("rev-parse", "--short=10", "HEAD");
  const date = git("log", "-1", "--format=%cs");
  return { commits, releases, commit, date };
})();

/** Harnesses whose prompt delivery is re-checked against the screen after the send: `Verify<Name>SubmissionContext` in internal/tmux. */
export const verified = (() => {
  const names = new Set<string>();
  for (const f of readdirSync(join(repoRoot, "internal/tmux"))) {
    if (!f.endsWith(".go") || f.endsWith("_test.go")) continue;
    for (const m of read(`internal/tmux/${f}`).matchAll(/^func Verify(\w+)SubmissionContext\(/gm)) names.add(m[1]!.toLowerCase());
  }
  const byName: Record<string, string> = { claude: "cc", codex: "cod", grok: "grok", omp: "omp", pi: "pi", opencode: "oc", gemini: "gmi" };
  return new Set([...names].map((n) => byName[n] ?? n));
})();

/** Tables in NTM's runtime SQLite store. */
export const tables = (() => {
  const names = new Set<string>();
  const sources = [
    ...readdirSync(join(repoRoot, "internal/state"))
      .filter((f) => f.endsWith(".go") && !f.endsWith("_test.go"))
      .map((f) => `internal/state/${f}`),
    ...readdirSync(join(repoRoot, "internal/state/migrations"))
      .filter((f) => f.endsWith(".sql"))
      .map((f) => `internal/state/migrations/${f}`),
  ];
  for (const f of sources) {
    for (const m of read(f).matchAll(/CREATE TABLE(?: IF NOT EXISTS)? ["`]?(\w+)/gi)) names.add(m[1]!.toLowerCase());
  }
  return names.size;
})();

export const install = `curl -fsSL "https://raw.githubusercontent.com/Dicklesworthstone/ntm/main/install.sh?$(date +%s)" | bash -s -- --easy-mode`;

export { presets };

/** The colours NTM's own dashboard gives each harness (internal/tui/theme, Catppuccin Mocha); the four it leaves unset take the remaining Mocha hues. */
export const agentColour: Record<string, string> = {
  cc: "#cba6f7",
  cod: "#89b4fa",
  gmi: "#f9e2af",
  agy: "#89dceb",
  grok: "#f5e0dc",
  oc: "#b4befe",
  omp: "#f5c2e7",
  pi: "#74c7ec",
  cursor: "#94e2d5",
  windsurf: "#f2cdcd",
  aider: "#fab387",
  ollama: "#a6e3a1",
};

export const grouped = (n: number) => n.toLocaleString("en-US");
export const thousands = (n: number) => `${Math.round(n / 1000).toLocaleString("en-US")}k`;
