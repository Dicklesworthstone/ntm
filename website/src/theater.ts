/**
 * The live console right under the hero: NTM's own Go code, compiled to WebAssembly, run on real inputs.
 * Each tab opens on its first sample with the answer the same WebAssembly module gave when the site was built
 * (chapters/_go-at-build.ts), so the page never shows an empty box; figures/theater.ts then starts the engine
 * and replaces each answer with the one the browser computes. The samples reach the browser in the console's
 * own script (build.ts serves them as the module virtual:theater), not in the page.
 */
import { readFileSync } from "node:fs";
import { join } from "node:path";
import { facts, presets, repoRoot } from "./data";
import demos from "./generated/demos.json";
import type { Bead, Demos } from "./figures/lib";
import { blob, tree } from "./site";
import { escape, icon, title, type ICONS } from "./parts";
import * as V from "./figures/_theater-view";
import { checkAtBuild, go, must, parseAtBuild } from "./chapters/_go-at-build";
import { parity, pkgs, timing } from "./chapters/_live";

/* ---------- The samples: NTM's own inputs, each answered by its Go at build ---------- */

const D = demos as unknown as Demos;
/** Every sample's clock: the answers must not depend on when the site is built. */
const NOW = "2026-12-05T15:00:00Z";

/** 1. Read a pane: captures from internal/agent's tests and internal/health's calibration set. */
function panes(): V.Theater["pane"] {
  const capture = (file: string): [string, string] => {
    const c = D.panes.captures.find((x) => x.file === file);
    if (c) return [c.capture, c.agent_type];
    // The agent-type hint each capture is parsed with (the codes the page's picker offers).
    const hint = ({ claude: "cc", omp: "omp" } as Record<string, string>)[file.split("_")[0]!];
    must(hint, `no agent type for ${file}`);
    return [readFileSync(join(repoRoot, "internal/agent/testdata", file), "utf8"), hint];
  };
  const calibration = (id: string): [string, string, string] => {
    const c = D.panes.calibration.find((x) => x.id === id);
    must(c, `calibration fixture ${id} is missing`);
    return [c.capture, c.agent_type, `internal/health/testdata/calibration/${c.file}`];
  };
  const sample = (id: string, label: string, note: string, [capture, agent_type]: [string, string]) => ({
    id,
    label,
    note,
    input: { capture, agent_type },
    output: { parse: parseAtBuild<V.Reading>(capture, agent_type), health: go("paneHealth", { capture, agent_type }) },
  });
  const testdata = (id: string, label: string, file: string) => sample(id, label, `internal/agent/testdata/${file}`, capture(file));
  const calibrated = (id: string, label: string, fixture: string) => {
    const [c, t, note] = calibration(fixture);
    return sample(id, label, note, [c, t]);
  };
  return [
    testdata("cc-limit", "Claude Code, out of quota", "cc_ratelimit.txt"),
    testdata("cod-work", "Codex, writing code", "cod_working.txt"),
    testdata("gmi-limit", "Gemini, quota spent", "gmi_ratelimit.txt"),
    calibrated("panic", "A Go panic", "crash-unrecovered-go-panic"),
    calibrated("recovered", "Panic, then a prompt", "recovered-prompt-after-panic"),
    testdata("omp-sub", "Oh My Pi, running subagents", "omp_nerd_working_subagents.txt"),
    testdata("cc-work", "Claude Code, mid-turn", "claude_working_monitor.txt"),
  ];
}

/** 2. Hand out work: two epics from NTM's tracker, replayed from an earlier state, to three idle panes and a busy one. */
function assignments(): V.Theater["assign"] {
  const agents: V.HandIn["agents"] = [
    { id: "cc_1", agent_type: "cc", pane_index: 1, idle: true, context_usage: 0.31 },
    { id: "cc_2", agent_type: "cc", pane_index: 2, idle: false, context_usage: 0.62, active_assignments: 1 },
    { id: "cod_1", agent_type: "cod", pane_index: 3, idle: true, context_usage: 0.12 },
    { id: "gmi_1", agent_type: "gmi", pane_index: 4, idle: true, context_usage: 0.78 },
  ];
  // Reopens the epic as it stood before the beads in done were closed: open and unclaimed, so no assignee yet.
  const sample = (id: string, label: string, epicId: string, done: string[], gate = "") => {
    const epic = D.beads.epics.find((e) => e.epic === epicId);
    must(epic, `epic ${epicId} is missing from demos.json`);
    const beads: Bead[] = epic.beads.map(({ assignee: _, ...b }) => ({
      ...b,
      status: done.includes(b.id) ? "closed" : "open",
      ...(b.id === gate ? { labels: [...(b.labels ?? []), "human-gated"] } : {}),
    }));
    const input: V.HandIn = { beads, agents, now: NOW, ...(gate ? { gated_labels: ["human-gated"] } : {}) };
    return { id, label, note: `${epicId} · ${epic.title}`, input, output: go("handOut", input) };
  };
  const out = [
    sample("retry-gated", "Design done, one held for review", "bd-hh0ac.6", ["bd-hh0ac.6.1"], "bd-hh0ac.6.2"),
    sample("retry-start", "Retry policies, from the start", "bd-hh0ac.6", []),
    sample("hooks-mid", "Webhooks, dispatcher shipped", "bd-3s2f", ["bd-2o8r"]),
  ];
  // The default must hand out work, hold the gated bead and reserve files.
  const first = out[0]!.output;
  must(first.plan.recommendations.length >= 2, `the default hand-out recommends ${first.plan.recommendations.length} beads`);
  must(
    first.eligibility.excluded.some((x) => x.id === "bd-hh0ac.6.2" && x.reasons.includes("operator_gated")),
    "the default hand-out no longer holds the human-gated bead",
  );
  // From the start, the design task unblocks the six migrations, and the planner's score counts it.
  const design = out[1]!.output.plan.recommendations.find((r) => r.bead_id === "bd-hh0ac.6.1");
  must(design && design.score_components.unblock_impact === 1 && out[1]!.output.graph["bd-hh0ac.6.1"]?.unblocks_ids.length === 6, "the from-the-start hand-out no longer scores what bd-hh0ac.6.1 unblocks");
  return out;
}

/** 3. Guard the shell: the policy presets, opening on the command hidden in a substitution. */
function guard(): V.Theater["policy"] {
  const out = presets.policy.map((c, i) => ({ id: `p${i}`, label: c.label, input: { command: c.command }, output: checkAtBuild<V.Verdict>(c.command) }));
  must(out.length, "presets.json has no policy commands");
  const i = out.findIndex((s) => s.input.command.includes("$("));
  if (i > 0) [out[0], out[i]] = [out[i]!, out[0]!];
  return out;
}

/** 4. Scrub secrets: internal/redaction's own test values, in the lines an agent's shell would print them in. */
function secrets(): V.Theater["redact"] {
  const R = D.redaction;
  const byCategory = (category: string) => {
    const c = R.categories.find((x) => x.category === category);
    must(c, `no redaction test case for ${category}`);
    return c.input;
  };
  const byName = (name: string) => {
    const c = R.categories.find((x) => x.name === name);
    must(c, `no redaction test case named ${name}`);
    return c.input;
  };
  const sample = (id: string, label: string, note: string, text: string, want: string[], none = false) => {
    const output = go("redact", { text });
    const found = new Set(output.findings.map((f) => f.category));
    for (const w of want) must(found.has(w), `${id}: no ${w} finding`);
    must(!none || !output.findings.length, `${id}: expected no findings, got ${output.findings.length}`);
    return { id, label, note, input: { text }, output };
  };
  const shell = [
    "$ cat .env.local",
    `DATABASE_URL=${byCategory("DATABASE_URL")}`,
    `AWS_ACCESS_KEY_ID=${byName("AWS Access Key ID (AKIA)")}`,
    byCategory("AWS_SECRET_KEY"),
    byCategory("PASSWORD"),
    R.not_secrets[0]!,
    `$ curl -s -H "Authorization: ${byCategory("BEARER_TOKEN")}" https://ci.internal/api/runs`,
    "$ head -1 deploy/id_rsa",
    byCategory("PRIVATE_KEY"),
  ].join("\n");
  const providers = ["OpenAI project key", "Anthropic key", "GitHub personal token (ghp)", "Google API key", "JWT token"].flatMap((n) => R.categories.filter((c) => c.name === n));
  return [
    sample("shell", "An agent's shell", "values from internal/redaction's tests", shell, ["DATABASE_URL", "AWS_ACCESS_KEY", "AWS_SECRET_KEY", "PASSWORD", "BEARER_TOKEN", "PRIVATE_KEY"]),
    sample("providers", "Provider tokens", "one test case per provider", providers.flatMap((c) => [`# ${c.name}`, c.input]).join("\n"), providers.map((c) => c.category)),
    sample("lookalikes", "Look-alikes it leaves alone", "password_false_positive_test.go", R.not_secrets.join("\n"), [], true),
    sample("passwords", "Passwords it still catches", "password_false_positive_test.go", R.real_passwords.join("\n"), ["PASSWORD"]),
  ];
}

/** 5. Talk in TOON: robot-output envelopes from NTM's token corpus. */
function encodings(): V.Theater["toon"] {
  const COMMAND: Record<string, string> = { status: "--robot-status", agent_names: "--robot-agent-names", alerts: "--robot-alerts", tail: "--robot-tail", error: "an error envelope" };
  return ["status__25_scale5.json", "status__21_scale1.json", "agent_names__33_scale2.json", "alerts__28_scale2.json", "tail__43_scale1.json", "error__36_session_not_found.json"].map((f) => {
    const text = D.toon.files.find((t) => t.file === f)?.text;
    must(text, `token corpus file ${f} is missing from demos.json`);
    const kind = f.split("__")[0]!;
    let label = COMMAND[kind]!;
    let note = f;
    if (kind === "status") {
      const s = JSON.parse(text) as { sessions: unknown[]; summary: { total_agents: number } };
      label = `${label}, ${s.sessions.length} sessions`;
      note = `${s.sessions.length} sessions, ${s.summary.total_agents} agents · ${f}`;
    }
    return { id: f.replace(/\.json$/, ""), label, note, input: { json: text }, output: go("toon", { json: text }) };
  });
}

/** 6. Reservations: pattern pairs from reservationpath's tests, and worked examples of agents waiting on each other. */
function overlaps(): V.Theater["overlap"] {
  const PAIRS = [
    ["src/*/main.go", "src/service/*.go"],
    ["src/[a-c]*", "src/[d-f]*"],
    ["src/**/test?.go", "src/pkg/*1.go"],
    ["src/*/main.go", "src/service/*.rs"],
    ["src/**/a/**/b.go", "src/x/ab.go"],
    ["src/*", "src/nested/file.go"],
  ];
  const out: V.Theater["overlap"] = [];
  for (const [a, b] of PAIRS)
    for (const r of D.reservations.overlap.filter((x) => x.a === a && x.b === b)) {
      const output = go("globOverlap", { a: r.a, b: r.b });
      must(output.may_overlap === r.want, `${r.a} ~ ${r.b}: NTM no longer agrees with its test`);
      out.push({ id: `g${out.length}`, label: `${r.a}  ·  ${r.b}`, input: { a: r.a, b: r.b }, output, want: r.want });
    }
  must(out.length >= 4, `found only ${out.length} of the glob pairs in reservationpath's tests`);
  return out;
}
function deadlocks(): V.Theater["deadlock"] {
  const edge = (waiter: string, holder: string, resource: string, since: string) => ({ waiter, holder, resource, reason: "reservation", since: `2026-12-05T${since}:00Z` });
  const sample = (id: string, label: string, note: string, ...edges: ReturnType<typeof edge>[]) => ({ id, label, note, input: { edges, now: NOW }, output: go("detectDeadlocks", { edges, now: NOW }) });
  return [
    sample(
      "ring",
      "Three agents in a ring",
      "a worked example",
      edge("BlueLake", "GreenCastle", "internal/store/migrations/**", "14:40"),
      edge("GreenCastle", "RedStone", "internal/ledger/post.go", "14:44"),
      edge("RedStone", "BlueLake", "internal/api/**", "14:47"),
      edge("AmberRiver", "BlueLake", "internal/api/router.go", "14:50"),
    ),
    sample("pair", "Two agents, crossed", "a worked example", edge("BlueLake", "GreenCastle", "internal/auth/session.go", "14:31"), edge("GreenCastle", "BlueLake", "internal/auth/token.go", "14:36")),
    sample(
      "queue",
      "A queue, no cycle",
      "a worked example",
      edge("BlueLake", "GreenCastle", "internal/api/**", "14:40"),
      edge("GreenCastle", "RedStone", "internal/ledger/post.go", "14:44"),
      edge("AmberRiver", "RedStone", "internal/ledger/post.go", "14:52"),
    ),
  ];
}

/** Every tab's samples and NTM's answers: printed into the page here, and handed to the console's script by build.ts. */
export const samples: V.Theater = {
  now: NOW,
  pane: panes(),
  assign: assignments(),
  policy: guard(),
  redact: secrets(),
  toon: encodings(),
  overlap: overlaps(),
  deadlock: deadlocks(),
};
const data = samples;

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
    blurb: "Working, waiting, out of quota or crashed: NTM tells which from the screen, and finds the provider’s reset time. These captures come from its test suite. Edit one, or paste your own.",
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
    blurb: "Type any shell command and get NTM’s verdict, with the rule that decided it: blocked, needs approval, or allowed. Pick an example or type your own.",
  },
  {
    id: "redact",
    label: "Scrub secrets",
    icon: "lock",
    runs: "internal/redaction",
    pkgs: [["internal/redaction", tree("internal/redaction")]],
    blurb: "The scanner NTM runs over text it sends, saves or serves. The `standard` safety profile flags keys, tokens, passwords and connection strings, `safe` redacts them, as here, and `paranoid` blocks the send; look-alikes pass. The values are internal/redaction’s own test cases.",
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
    blurb: "`--robot-format=toon` hands agents NTM’s robot output in fewer tokens. These envelopes come from its token corpus; edit the JSON and watch the count.",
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
  `<div class="th-chips" role="group" aria-label="Samples">${list.map((s, i) => `<button type="button" class="chip" data-${name}="${escape(s.id)}" aria-pressed="${i === 0}">${escape(s.label)}</button>`).join("")}</div>`;

const head = (label: string, extra = "") => `<div class="th-ph"><p class="micro">${label}</p>${extra}</div>`;
const diag = (input: string, extra: string) => `<div class="th-diag" data-diag><p>Input <b data-size>${V.bytes(input)}</b> · <b data-lines>${V.lines(input)}</b></p>${extra}${parity()}</div>`;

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
<div class="th-out">${head("The hand-out", timing(t.runs))}<div class="th-res" data-result aria-live="polite">${V.handResult(s.input, s.output)}</div></div></div>${diag(JSON.stringify(s.input), "<p>Calls <b>handOut</b>: eligibility, bv’s graph signals for the epic, planner, reservations</p>")}`;
    }
    case "policy": {
      const s = data.policy[0]!;
      const count = (a: string) => facts.policy.rules.filter((r) => r.action === a).length;
      const rules = `<dl class="pv-counts"><div><dt>Blocked</dt><dd>${count("block")}</dd><dd>command patterns</dd></div><div><dt>Need approval</dt><dd>${count("approve")}</dd><dd>before they run</dd></div><div><dt>Allowed</dt><dd>${count("allow")}</dd><dd>safe forms, explicitly</dd></div></dl>`;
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
<p class="kicker">The same packages the <code>ntm</code> binary is built from, compiled to WebAssembly and answering live in this tab. The samples come from NTM’s repository: pane captures from its tests, its own task backlog, its policy presets and its robot output.</p></div></div>
<div class="th" id="fig-theater" data-fig="theater">
<div class="th-bar"><p class="th-dots" aria-hidden="true"><i></i><i></i><i></i></p><p class="th-name">ntm · live engine</p><p class="th-tags"><span>Go → WebAssembly</span><span>Web Worker</span><span>Same input, same answer</span></p><p class="th-live" data-live><i aria-hidden="true"></i><span>Answers printed at build</span></p></div>
<div class="th-tabs" role="tablist" aria-label="What to run">${TABS.map((t, i) => `<button type="button" role="tab" class="th-tab" id="th-tab-${t.id}" data-tab="${t.id}" aria-controls="th-${t.id}" aria-selected="${i === 0}" tabindex="${i === 0 ? 0 : -1}">${icon(t.icon)}<span>${escape(t.label)}</span></button>`).join("")}</div>
${TABS.map(
  (t, i) => `<div class="th-panel" id="th-${t.id}" role="tabpanel" aria-labelledby="th-tab-${t.id}" data-panel="${t.id}"${i === 0 ? " data-on" : ""}>
<div class="th-intro"><h3 class="th-title">${escape(t.label)}</h3><p class="th-blurb">${md(t.blurb)}</p>${pkgs(t.pkgs)}</div>
${body(t)}</div>`,
).join("")}
</div></div></section>`;
