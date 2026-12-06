import { api, facts, grouped } from "../data";
import { blob } from "../site";
import { chapterClose, chapterOpen, embed, escape, figure, section, type Chapter } from "../parts";
import * as E from "../figures/_encodings-view";
import { detailHtml, opening } from "../figures/robot";
import { go } from "./_go-at-build";
import { foot, timing } from "./_live";

const corpus = facts.encodings.corpus;
/** Two snapshots from the token corpus: the markdown NTM renders (facts.json), and the TOON its encoder makes, here at build as in the page. */
const snapshots: E.Snapshot[] = facts.encodings.snapshots.map((s) => ({ ...s, ...go("toon", { json: s.json }) }));
const toonSaved = E.saved(corpus.toon_tokens, corpus.toon_json);
const mdSaved = E.saved(corpus.md_tokens, corpus.md_json);

export const automate: Chapter = {
  id: "automate",
  number: "07",
  label: "Robot mode and API",
  short: "Automate",
  icon: "robot",
  colour: "#b4befe",
  title: "Anything you can do, an agent can do in *JSON*.",
  thesis: `NTM is built to be run by agents as much as by people: every \`--robot-*\` command prints one JSON envelope with fixed exit codes, the binary describes its own surface, and \`ntm serve\` puts the same operations behind REST and live streams.`,
  sections: [
    ["robot", `All ${facts.robot.commands.length} commands`],
    ["encodings", "Fewer tokens"],
    ["api", "REST and streams"],
  ],
  blurb: `NTM exposes ${facts.robot.commands.length} JSON robot commands and ${api.operations} REST operations, so scripts and AI agents can drive a swarm as fully as a person can.`,
  facts: [
    [String(facts.robot.commands.length), "robot commands in " + String(facts.robot.categories.length) + " areas"],
    [String(api.operations), "REST operations, plus SSE and WebSocket streams"],
    ["3", "exit codes: ok, error, unavailable"],
    [`${toonSaved}%`, `fewer tokens as TOON, across all ${corpus.envelopes} corpus envelopes`],
  ],
};

const CATEGORY: Record<string, string> = {
  state: "State",
  attention: "Attention",
  ensemble: "Ensembles",
  control: "Control",
  spawn: "Spawn",
  beads: "Beads",
  bv: "Triage",
  cass: "CASS",
  pipeline: "Pipelines",
  utility: "Utility",
};

/** A short JSON envelope, coloured as the page's wells colour JSON: keys, strings, booleans, and an elision. */
const k = (key: string) => `<span class="k">"${key}"</span>`;
const str = (v: string) => `<span class="s">"${escape(v)}"</span>`;
const bool = (v: boolean) => `<span class="b">${v}</span>`;
const cut = (open: string, close: string) => `${open} <span class="c">…</span> ${close}`;
const envelope = (lines: [string, string][]) => `{ ${lines.map(([key, v]) => `${k(key)}: ${v}`).join(",\n  ")} }`;

/**
 * The three exit codes (internal/robot ExitCodeForResponse) and an envelope of each kind: a --robot-status reply and
 * a SESSION_NOT_FOUND error from the token corpus, and a NOT_IMPLEMENTED refusal with the hint NTM attaches to it.
 */
const CODES: [code: string, cls: string, name: string, when: string, act: string, env: string][] = [
  [
    "0",
    "ok",
    "Success",
    "<code>success: true</code>",
    "Use the data",
    envelope([
      ["success", bool(true)],
      ["timestamp", str("2026-08-16T12:00:00Z")],
      ["sessions", cut("[", "]")],
      ["summary", cut("{", "}")],
    ]),
  ],
  [
    "1",
    "err",
    "Error",
    "an <code>error_code</code> says which",
    "Handle it, or retry",
    envelope([
      ["success", bool(false)],
      ["error_code", str("SESSION_NOT_FOUND")],
      ["error", str("session 'myproject' not found")],
      ["hint", str("Use 'ntm list' to see available sessions")],
    ]),
  ],
  [
    "2",
    "na",
    "Unavailable",
    "<code>NOT_<wbr>IMPLEMENTED</code>",
    "Skip it and carry on",
    envelope([
      ["success", bool(false)],
      ["timestamp", str("2026-08-16T12:00:00Z")],
      ["error_code", str("NOT_IMPLEMENTED")],
      ["hint", str("Automated prompt delivery is not supported for this agent harness; inspect capability metadata before dispatching")],
    ]),
  ],
];

function contract() {
  return `<div class="ct"><div class="ct-codes" role="group" aria-label="Exit codes">${CODES.map(
    ([code, cls, name, when, act], i) =>
      `<button type="button" class="ct-code ${cls}" data-code="${code}" aria-pressed="${i === 1}"><b>${code}</b><span class="ct-name">${name}</span><span class="ct-when">${when}</span><span class="ct-act">${act}</span></button>`,
  ).join("")}</div>
<div class="ct-env"><p class="micro">The envelope every robot command prints</p><pre class="well" data-env data-code="1">${CODES[1]![5]}</pre></div></div>${embed("envelopes", Object.fromEntries(CODES.map((c) => [c[0], c[5]])))}`;
}

function encodingsFigure() {
  const snaps = snapshots;
  const s = snaps[0]!;
  const column = (id: string, name: string, flag: string, body: string, meter: string, extra = "") =>
    `<article class="ez-col ${id}" data-col="${id}"><header class="ez-head"><p class="ez-name">${name}</p><code>${flag}</code>${extra}</header><div class="ez-meter" data-meter>${meter}</div><pre class="ez-out" data-out tabindex="0" aria-label="${escape(name)} output">${body}</pre></article>`;
  const floor = (name: string, saved: number, floorPct: number, over: string, test: string) =>
    `<li class="ez-floor"><p class="ez-fname"><b>${name}</b><span>${over}</span></p><div class="ez-track" role="img" aria-label="${name}: ${saved}% fewer tokens than JSON, measured; the test's floor is ${floorPct}%"><i class="ez-fill" style="transform:scaleX(${saved / 100})"></i><i class="ez-tick" style="left:${floorPct}%"><span>floor ${floorPct}%</span></i></div><p class="ez-fval"><b>${saved}%</b> fewer</p><code class="ez-test">${test}</code></li>`;
  return figure({
    name: "encodings",
    todo: "One system snapshot, three ways an agent can read it",
    kind: "live",
    source: ["corpus"],
    body: `<div class="ez">
<div class="ez-top"><div class="presets" role="group" aria-label="Snapshot size">${snaps.map((x, i) => `<button type="button" class="chip" data-snap="${i}" aria-pressed="${i === 0}">${E.label(x)}</button>`).join("")}</div>${timing("internal/robot · toon.go")}</div>
<div class="ez-cols">${column("json", "JSON", "--robot-snapshot", E.text(s.json), E.meter(s.json_tokens, s.json_tokens))}${column("toon", "TOON", "--robot-format=toon", E.text(s.toon), E.meter(s.toon_tokens, s.json_tokens), `<span class="ez-live">live</span>`)}${column("md", "Markdown", "--robot-markdown", E.text(s.markdown), E.meter(s.markdown_tokens, s.json_tokens))}</div>
<div class="ez-floors"><p class="micro">Across NTM’s whole token corpus, measured as its tests measure it</p><ul>${floor("TOON", toonSaved, corpus.toon_floor, `${corpus.toon_encodable} envelopes, every surface`, "TestTokenCorpus_TOONFloor")}${floor("Markdown", mdSaved, corpus.md_floor, `${corpus.snapshots} system snapshots`, "TestTokenCorpus_MarkdownFloor")}</ul></div>
${foot({ tab: ["toon", "Edit an envelope in the live console"] })}
</div>${embed("snapshots", snaps)}`,
    note: "Tokens are counted by NTM’s own estimator, `internal/tokens`. NTM’s tests fail if either encoding’s savings drop below its floor, pinned ten points under what was measured.",
  });
}

export function renderAutomate() {
  const cmds = facts.robot.commands.map((c) => ({
    n: c.name,
    f: c.flag,
    c: c.category,
    s: c.summary ?? c.description ?? "",
    p: (c.parameters ?? []).map((p) => [p.flag, p.type, p.required ? 1 : 0, p.description] as const),
    e: (c.examples ?? []).slice(0, 2),
    id: c.schema_id ?? "",
  }));
  const counts = new Map<string, number>();
  for (const c of cmds) counts.set(c.c, (counts.get(c.c) ?? 0) + 1);
  const cats = facts.robot.categories.filter((c) => counts.has(c));
  const topTags = api.tags.slice(0, 18);
  const restOps = api.tags.slice(18).reduce((a, [, n]) => a + n, 0);
  const max = topTags[0]![1];
  return (
    chapterOpen(automate) +
    section({
      id: "robot",
      eyebrow: "ntm --robot-capabilities",
      title: `${facts.robot.commands.length} commands, *one contract*.`,
      kicker:
        "Every robot command answers with the same envelope and one of three exit codes. The list comes straight from `ntm --robot-capabilities`: search it, filter by area, and open any command for its parameters and examples.",
      more: ["Robot mode in AGENTS.md", blob("AGENTS.md#robot-mode-api-design")],
      body: figure({
        name: "robot",
        todo: "Pick an exit code, then search the robot surface",
        kind: "source",
        source: ["capabilities"],
        noscript: "With JavaScript on, the list fills with every command: search it, filter it, and open any one.",
        body: `${contract()}<div class="explorer">
<div class="ex-bar"><label class="search"><span class="sr">Search commands</span><input type="search" placeholder="Search: send, context, mail, quota…" autocomplete="off" spellcheck="false" data-q></label><p class="ex-count" data-count aria-live="polite">${cmds.length} commands</p></div>
<div class="presets" role="group" aria-label="Filter by area"><button type="button" class="chip" data-cat="" aria-pressed="true">All <small>${cmds.length}</small></button>${cats.map((c) => `<button type="button" class="chip" data-cat="${c}" aria-pressed="false">${escape(CATEGORY[c] ?? c)} <small>${counts.get(c)}</small></button>`).join("")}</div>
<div class="ex-grid"><ul class="ex-list" data-list aria-label="Robot commands"></ul><div class="ex-detail" data-detail tabindex="0" role="region" aria-label="The selected command" aria-live="polite">${detailHtml(opening(cmds), CATEGORY)}</div></div>
</div>${embed("commands", cmds)}${embed("cats", CATEGORY)}`,
        note: "Key arrays are always present, so an empty one means NTM looked and found nothing.",
      }),
    }) +
    section({
      id: "encodings",
      eyebrow: "--robot-format=toon · --robot-markdown",
      title: "The same answer in *fewer tokens*.",
      guide: {
        see: "One `--robot-snapshot` from NTM’s token corpus as JSON, as TOON (encoded live by NTM’s own encoder) and as `--robot-markdown` renders it.",
        try: "Switch to the bigger snapshot and compare the three bars. Then edit an envelope of your own in the live console.",
        why: "An agent pays for every token it reads. TOON keeps every field in fewer tokens; markdown keeps the summary an agent acts on in far fewer.",
      },
      more: ["Read toon.go", blob("internal/robot/toon.go")],
      body: encodingsFigure(),
    }) +
    section({
      id: "api",
      eyebrow: "ntm serve",
      title: `*${api.operations} operations* over REST, SSE and WebSockets.`,
      kicker: `\`ntm serve\` runs the same operations over HTTP, described by an OpenAPI ${api.openapi} document that NTM generates from its own router (${grouped(api.schemas)} schemas), with Swagger UI built in.`,
      more: ["Read openapi.json", blob("docs/openapi.json")],
      body: figure({
        name: "api",
        todo: "Operations per area of the API",
        kind: "source",
        source: ["openapi"],
        body: `<div class="api"><ul class="bars">${topTags
          .map(([t, n]) => `<li><span class="bl">${escape(t)}</span><span class="bt"><i style="width:${(n / max) * 100}%"></i></span><b>${n}</b></li>`)
          .join("")}<li class="rest"><span class="bl">${api.tags.length - topTags.length} more areas</span><span class="bt"></span><b>${restOps}</b></li></ul>
<div class="api-facts"><div><small>Methods</small><p>${Object.entries(api.methods)
          .sort((a, b) => b[1] - a[1])
          .map(([m, n]) => `<code>${m.toUpperCase()}</code> ${n}`)
          .join(" · ")}</p></div><div><small>Authentication</small><p>Local loopback by default. API keys, OIDC (RS256, PS256, ES256, ES384, EdDSA) or mutual TLS for remote use, with role-based scopes.</p></div><div><small>WebSockets</small><p>A credential buys a 30-second, single-use ticket, so tokens never appear in URLs or logs.</p></div><div><small>Limits</small><p>Per-IP and per-principal token buckets, 100 requests per second with a burst of 200 by default.</p></div></div></div>`,
        note: "`ntm web` serves the browser dashboard together with the same API.",
      }),
    }) +
    chapterClose
  );
}

