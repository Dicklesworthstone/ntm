import { api, facts, grouped, presets } from "../data";
import { blob } from "../site";
import { chapterClose, chapterOpen, embed, escape, figure, section, seg, type Chapter } from "../parts";

export const automate: Chapter = {
  id: "automate",
  number: "07",
  label: "Robot mode and API",
  short: "Automate",
  icon: "robot",
  colour: "#b4befe",
  title: "Anything you can do, *an agent can do in JSON*.",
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
    [`${Math.round((1 - facts.encodings.reduce((a, e) => a + (e.toon_tokens ?? e.json_tokens), 0) / facts.encodings.reduce((a, e) => a + e.json_tokens, 0)) * 100)}%`, "fewer tokens as TOON, on five corpus envelopes"],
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
  const enc = facts.encodings.map((e, i) => ({ label: presets.encodings[i]!.label, json: e.json, toon: e.toon ?? "", jt: e.json_tokens, tt: e.toon_tokens ?? 0 }));
  const first = enc[0]!;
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
        "The list the binary reports about itself, read when this page was built. Search it, filter by area, open any command for its parameters and examples.",
      more: ["Robot mode in AGENTS.md", blob("AGENTS.md#robot-mode-api-design")],
      body: figure({
        name: "robot",
        todo: "Search the robot surface, then open a command",
        kind: "source",
        source: ["capabilities"],
        scripted: true,
        room: [2440, 1720, 720],
        body: `<div class="explorer">
<div class="ex-bar"><label class="search"><span class="sr">Search commands</span><input type="search" placeholder="Search: send, context, mail, quota…" autocomplete="off" spellcheck="false" data-q></label><p class="ex-count" data-count aria-live="polite">${cmds.length} commands</p></div>
<div class="chips" role="group" aria-label="Filter by area"><button type="button" class="chip" data-cat="" aria-pressed="true">All <small>${cmds.length}</small></button>${cats.map((c) => `<button type="button" class="chip" data-cat="${c}" aria-pressed="false">${escape(CATEGORY[c] ?? c)} <small>${counts.get(c)}</small></button>`).join("")}</div>
<div class="ex-grid"><ul class="ex-list" data-list aria-label="Robot commands"></ul><div class="ex-detail" data-detail tabindex="0" role="region" aria-label="The selected command" aria-live="polite"></div></div>
</div>${embed("commands", cmds)}${embed("cats", CATEGORY)}`,
        note: "From `robot.GetCapabilities()`. Exit codes: 0 success, 1 error (`success: false` with an `error_code` such as `SESSION_NOT_FOUND` or `TIMEOUT`), 2 unavailable (`NOT_IMPLEMENTED`, skip it gracefully). Critical arrays such as `sessions` and `panes` are always present, and empty means “checked, found nothing”.",
      }),
    }) +
    section({
      id: "encodings",
      eyebrow: "--robot-format=toon",
      title: "The same answer *in fewer tokens*.",
      kicker:
        "An agent pays for every token it reads, so robot output can also come as TOON: tab-separated rows under a schema header. Real envelopes from NTM’s token corpus, encoded by its production renderer.",
      layout: "split",
      body: figure({
        name: "encodings",
        todo: "Compare one envelope in both encodings",
        kind: "source",
        source: ["corpus"],
        room: [710, 660, 670],
        body: `<div class="controls stack">${seg("env", "Envelope", enc.map((e, i) => [String(i), e.label]), "0")}${seg("fmt", "Encoding", [["json", "JSON"], ["toon", "TOON"]], "json")}</div>
<div class="enc-meter"><div><small>JSON</small><b data-jt>${first.jt}</b></div><div><small>TOON</small><b data-tt>${first.tt}</b></div><div><small>Saved</small><b data-save>${Math.round((1 - first.tt / first.jt) * 100)}%</b></div></div>
<pre class="well enc" data-out tabindex="0" aria-label="Encoded output">${escape(first.json)}</pre>${embed("enc", enc)}`,
        note: "Estimated tokens, at about 3.5 characters per token (internal/tokens); the corpus fixes its timestamps so the files never change. Across the whole corpus, the test suite holds TOON to at least 29.4% fewer tokens than JSON and markdown to at least 73.8% fewer. `--robot-terse` packs a session’s state into one line.",
      }),
    }) +
    section({
      id: "api",
      eyebrow: "ntm serve",
      title: `${api.operations} operations over *REST, SSE and WebSockets*.`,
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
        note: "Counted from docs/openapi.json when this page was built. `ntm web` serves the browser dashboard together with the same API.",
      }),
    }) +
    chapterClose
  );
}
