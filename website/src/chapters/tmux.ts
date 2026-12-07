import { facts } from "../data";
import { blob } from "../site";
import { chapterClose, chapterOpen, copy, escape, figure, icon, section, spell, type Chapter } from "../parts";

const gh = (r: string) => `https://github.com/Dicklesworthstone/${r}`;
export const TOOLS: [name: string, href: string, area: string, does: string, without: string][] = [
  ["Beads (br)", gh("beads_rust"), "work", "The task database NTM claims work from, atomically, in its SQLite file.", "Sessions, sending and pane state run as normal."],
  ["bv", gh("beads_viewer"), "work", "Graph ranking of ready work: what unblocks most, critical path, bottlenecks.", "`ntm work` and auto-assignment point you to the install."],
  ["Agent Mail", gh("mcp_agent_mail_rust"), "coord", "Agent identities, messages, file reservations and build slots.", "The commit guard warns, or blocks in strict mode."],
  ["CASS", gh("coding_agent_session_search"), "memory", "Relevant snippets from past agent sessions added to prompts, marked as untrusted data.", "Prompts go out as written."],
  ["cass-memory (cm)", gh("cass_memory_system"), "memory", "Procedural rules injected into sends and handoffs with `--with-memory`.", "Sends go out as written, and the JSON says so."],
  ["dcg", gh("destructive_command_guard"), "safety", "A second destructive-command check, also on text NTM sends to non-Claude panes.", "The Claude Code policy hook keeps guarding Claude Code panes."],
  ["CAAM", gh("coding_agent_account_manager"), "accounts", "Picks which subscription seat a new pane uses, and switches accounts on rate limits.", "Each pane uses the account its launch command names."],
  ["SLB", gh("simultaneous_launch_button"), "safety", "Mirrors two-person approval requests.", "NTM keeps its own approval records."],
  ["rano", gh("rano"), "observe", "Connections per agent process, in the dashboard’s network panel.", "The network panel says how to switch it on."],
  ["pt", gh("process_triage"), "observe", "Classifies agent processes as useful, waiting, idle, stuck or zombie.", "Pane states come from NTM’s own screen parser."],
  ["UBS", gh("ultimate_bug_scanner"), "safety", "Scans staged files in the pre-commit hook.", "The hook skips the scan and prints the install link."],
  ["rch", gh("remote_compilation_helper"), "builds", "Sends agents’ builds to remote workers through a Claude Code hook.", "Builds run locally."],
];
const AREA: Record<string, [label: string, colour: string]> = {
  work: ["Work graph", "#a6e3a1"],
  coord: ["Coordination", "#89b4fa"],
  memory: ["Memory", "#cba6f7"],
  safety: ["Safety", "#f38ba8"],
  accounts: ["Accounts", "#f9e2af"],
  observe: ["Observability", "#94e2d5"],
  builds: ["Builds", "#fab387"],
};

/** What NTM does with tmux alone, before any optional tool. */
const CORE = ["Swarms of agent CLIs","Pane state, parsed live", "Fenced, confirmed sends", "Claude Code policy hook", "Checkpoints and resume", `${facts.robot.commands.length} robot commands`, "REST API and dashboard"];

/** Where each tool sits around the hub on a wide screen: four across the top, two each side, four along the bottom. */
const SPOTS: [col: number, row: number][] = [
  [0, 0],
  [1, 0],
  [2, 0],
  [3, 0],
  [0, 1],
  [3, 1],
  [0, 2],
  [3, 2],
  [0, 3],
  [1, 3],
  [2, 3],
  [3, 3],
];

export const tmux: Chapter = {
  id: "tmux",
  number: "09",
  label: "Design",
  short: "Terminal",
  icon: "terminal",
  colour: "#94e2d5",
  title: "Every agent stays a real *terminal*.",
  thesis:
    "Watch any agent live, take over, hand it back. tmux gives every agent a real terminal you can attach to over SSH that outlives a dropped connection; NTM makes it dependable to drive.",
  sections: [
    ["compare", "tmux alone, and with NTM"],
    ["integrations", "Optional tools"],
  ],
  blurb: "Every NTM agent stays a real tmux terminal you can attach to, watch and take over, while NTM makes driving it dependable.",
  facts: [
    ["1", "required dependency: tmux"],
    [String(TOOLS.length), "optional tools it uses when they are installed"],
    ["0", "hosted services; it all runs on your machine"],
    ["2", "platforms, Linux and macOS, local or over SSH"],
  ],
};

const ROWS: [need: string, plain: string, ntm: string, to: string][] = [
  ["Run agents side by side", "Yes, by hand: split panes and start each CLI yourself.", "`ntm spawn` with counts per agent type, named panes, models, personas, worktrees.", "#spawn"],
  ["Know which agents are working", "Look at each pane.", "Parsed from every pane, with a confidence, as JSON or on the dashboard.", "#watch"],
  ["Know a prompt went in", "`send-keys` returns when the keys are typed.", "Readiness check, transport choice, identity fence, and on-screen confirmation for Claude Code, Codex, Grok Build, OpenCode, Oh My Pi and Pi.", "#send"],
  ["Choose the next task", "You decide and type it.", "Graph-ranked, claimed atomically, gated labels respected.", "#assign"],
  ["Keep agents off each other’s files", "Nothing.", "Reservations, renewal and a commit guard that names the holder.", "#locks"],
  ["Stop a destructive command", "Nothing.", "A policy hook in every Claude Code pane; dcg checks for text sent to others.", "#protect"],
  ["Recover after a crash", "Panes are gone; tmux-resurrect can bring back the layout.", "Checkpoints, saved sessions with native resume, receipts that refuse unsafe replays.", "#recover"],
  ["Let a program drive it", "tmux commands and string parsing.", `${facts.robot.commands.length} robot commands and a REST API with one JSON contract.`, "#automate"],
];

/** The hub's middle: what tmux alone gets you, and the tool picked around it. */
function core() {
  const [n, , area, does, without] = TOOLS[0]!;
  const [label, colour] = AREA[area]!;
  return `<div class="hub-core"><div class="hub-mark"><span class="hub-logo">${icon("terminal")}</span><p><b>NTM</b> + <b>tmux</b></p><small>the core, always on</small></div>
<ul class="hub-list" aria-label="What tmux alone gets you">${CORE.map((c) => `<li>${icon("check")}${escape(c)}</li>`).join("")}</ul>
<div class="hub-detail" data-detail data-on="true" style="--k:${colour}" aria-live="polite"><p class="hub-area" data-d="area">${escape(label)}</p><p class="hub-name" data-d="name">${escape(n)}</p><p class="hub-with"><b>Adds</b><span data-d="does">${copy(does)}</span></p><p class="hub-without"><b>Without it</b><span data-d="without">${copy(without)}</span></p></div></div>`;
}

export function renderTmux() {
  const center = { x: 200, y: 200 };
  // The first tool is printed picked, as the figure picks it when it starts (styled only with script, in ch-tmux.css),
  // so starting it changes nothing and nothing fades in.
  const spokes = SPOTS.map(([c, r], i) => `<line data-spoke="${i}"${i ? "" : ' class="picked"'} style="--k:${AREA[TOOLS[i]![2]]![1]}" x1="${c * 100 + 50}" y1="${r * 100 + 50}" x2="${center.x}" y2="${center.y}"/>`).join("");
  return (
    chapterOpen(tmux) +
    section({
      id: "compare",
      eyebrow: "ADR-0002",
      title: "What tmux gives you, and what *NTM adds*.",
      kicker: `${spell(ROWS.length, true)} jobs every swarm needs done, and who does each: you by hand, or NTM.`,
      more: ["Read ADR-0002", blob("docs/adr/0002-acp-vs-tmux-control-plane.md")],
      body: figure({
        name: "compare",
        todo: "The same jobs, with plain tmux and with NTM",
        source: ["adr"],
        body: `<div class="table-scroll" tabindex="0" role="region" aria-label="tmux compared with NTM"><table class="data compare"><thead><tr><th scope="col">You need to…</th><th scope="col">tmux by itself</th><th scope="col">With NTM</th></tr></thead><tbody>${ROWS.map(
          ([need, plain, ntm, to]) =>
            `<tr><th scope="row"><a href="${to}">${escape(need)}</a></th><td>${escape(plain).replace(/`(.+?)`/g, "<code>$1</code>")}</td><td>${escape(ntm).replace(/`(.+?)`/g, "<code>$1</code>")}</td></tr>`,
        ).join("")}</tbody></table></div>`,
        note: "NTM runs entirely on machines you control, locally or over SSH. There is no NTM service to sign up for.",
      }),
    }) +
    section({
      id: "integrations",
      eyebrow: "ntm deps · optional tools",
      title: "Besides your agent CLIs, only *tmux* is required.",
      kicker:
        "Install any of these and NTM picks it up and adds its features. Leave one out and everything else keeps working.",
      body: figure({
        name: "toolkit",
        todo: "Point at a tool to see what it adds; switch it off to see NTM without it",
        kind: "source",
        source: ["tools"],
        body: `<div class="hub">
<div class="tk-bar"><p class="tk-sum" aria-live="polite"><b data-count>${TOOLS.length}</b> of ${TOOLS.length} installed</p><div class="btnrow"><button type="button" class="btn sm" data-all="on">All installed</button><button type="button" class="btn sm" data-all="off">Only tmux</button></div></div>
<div class="hub-grid"><svg class="hub-spokes" viewBox="0 0 400 400" preserveAspectRatio="none" aria-hidden="true">${spokes}</svg>${core()}
<ul class="hub-tools">${TOOLS.map(([n, href, area, does, without], i) => {
          const [label, colour] = AREA[area]!;
          return `<li class="tk p${i}${i ? "" : " picked"}" data-on="true" data-i="${i}" tabindex="0" style="--k:${colour}"><div class="tk-head"><span class="tk-area">${escape(label)}</span><button type="button" class="sw" aria-pressed="true" aria-label="${escape(n)} installed"><i></i></button></div><p class="tk-name"><a class="txt" href="${href}">${escape(n)}</a></p><p class="tk-with">${copy(does)}</p><p class="tk-without"><b>Core NTM</b> ${copy(without)}</p></li>`;
        }).join("")}</ul></div>
<ul class="hub-legend" aria-label="Areas">${Object.values(AREA)
          .map(([label, colour]) => `<li style="--k:${colour}"><i></i>${escape(label)}</li>`)
          .join("")}</ul>
</div>`,
        note: "`ntm deps -v` lists every tool NTM found on this machine.",
      }),
    }) +
    chapterClose
  );
}
