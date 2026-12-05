import { facts } from "../data";
import { blob } from "../site";
import { chapterClose, chapterOpen, copy, escape, figure, section, type Chapter } from "../parts";

const gh = (r: string) => `https://github.com/Dicklesworthstone/${r}`;
export const TOOLS: [name: string, href: string, area: string, does: string, without: string][] = [
  ["Beads (br)", gh("beads_rust"), "work", "The task database NTM claims work from, atomically, in its SQLite file.", "No task assignment; sessions and sending still work."],
  ["bv", gh("beads_viewer"), "work", "Graph ranking of ready work: what unblocks most, critical path, bottlenecks.", "`ntm work` and auto-assignment report it missing, with an install hint."],
  ["Agent Mail", gh("mcp_agent_mail_rust"), "coord", "Agent identities, messages, file reservations and build slots.", "No reservations; the commit guard warns and lets commits through unless strict mode is on."],
  ["CASS", gh("coding_agent_session_search"), "memory", "Relevant snippets from past agent sessions added to prompts, marked as untrusted data.", "Prompts go out without history context."],
  ["cass-memory (cm)", gh("cass_memory_system"), "memory", "Procedural rules injected into sends and handoffs with `--with-memory`.", "Sends go out unchanged and the skip is noted in the JSON."],
  ["dcg", gh("destructive_command_guard"), "safety", "A second destructive-command check, also on text NTM sends to non-Claude panes.", "That check is skipped; the Claude policy hook still runs."],
  ["CAAM", gh("coding_agent_account_manager"), "accounts", "Picks which subscription seat a new pane uses, and switches accounts on rate limits.", "Panes launch on whatever account their command names."],
  ["SLB", gh("simultaneous_launch_button"), "safety", "Mirrors two-person approval requests.", "NTM keeps its own approval records."],
  ["rano", gh("rano"), "observe", "Connections per agent process, in the dashboard’s network panel.", "The panel says why it is empty instead of showing zero traffic."],
  ["pt", gh("process_triage"), "observe", "Classifies agent processes as useful, waiting, idle, stuck or zombie.", "No process triage signal."],
  ["UBS", gh("ultimate_bug_scanner"), "safety", "Scans staged files in the pre-commit hook.", "The scan passes with a note."],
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

export const tmux: Chapter = {
  id: "tmux",
  number: "09",
  label: "Design",
  short: "Why tmux",
  icon: "terminal",
  colour: "#94e2d5",
  title: "Why the control plane *is tmux*.",
  thesis:
    "Agent CLIs are terminal programs, and you need to be able to watch one, take over and hand back. tmux gives every agent a real terminal you can attach to over SSH that outlives a dropped connection; NTM makes it dependable to drive.",
  sections: [
    ["compare", "tmux alone, and with NTM"],
    ["integrations", "Optional tools"],
  ],
  blurb: "Why NTM keeps tmux as its control plane: every agent stays a real terminal a person can attach to, while NTM makes driving it dependable.",
  facts: [
    ["1", "required dependency: tmux"],
    [String(TOOLS.length), "optional tools it uses when they are installed"],
    ["0", "hosted services; it all runs on your machine"],
    ["2", "platforms: Linux and macOS"],
  ],
};

const ROWS: [need: string, plain: string, ntm: string, to: string][] = [
  ["Run agents side by side", "Yes, by hand: split panes and start each CLI yourself.", "`ntm spawn` with counts per agent type, named panes, models, personas, worktrees.", "#spawn"],
  ["Know which agents are working", "Look at each pane.", "Parsed from every pane, with a confidence, as JSON or on the dashboard.", "#watch"],
  ["Know a prompt went in", "`send-keys` returns when the keys are typed.", "Readiness check, transport choice, identity fence and, for six CLIs, a check of the screen afterwards.", "#send"],
  ["Choose the next task", "You decide and type it.", "Graph-ranked, claimed atomically, gated labels respected.", "#assign"],
  ["Keep agents off each other’s files", "Nothing.", "Reservations, renewal and a commit guard that names the holder.", "#locks"],
  ["Stop a destructive command", "Nothing.", "A policy hook in every Claude Code pane; dcg checks for text sent to others.", "#protect"],
  ["Recover after a crash", "Panes are gone; tmux-resurrect can bring back the layout.", "Checkpoints, saved sessions with native resume, receipts that refuse unsafe replays.", "#recover"],
  ["Let a program drive it", "tmux commands and string parsing.", `${facts.robot.commands.length} robot commands and a REST API with one JSON contract.`, "#automate"],
];


export function renderTmux() {
  return (
    chapterOpen(tmux) +
    section({
      id: "compare",
      eyebrow: "ADR-0002",
      title: "What tmux gives you, *and what NTM adds*.",
      kicker:
        "Every pane is still an ordinary tmux pane you can `attach`, `zoom` into and type in. A headless agent protocol was considered and deferred until CLIs offer one a person can still watch.",
      more: ["Read ADR-0002", blob("docs/adr/0002-acp-vs-tmux-control-plane.md")],
      body: figure({
        name: "compare",
        todo: "The same jobs, with plain tmux and with NTM",
        source: ["adr"],
        body: `<div class="table-scroll" tabindex="0" role="region" aria-label="tmux compared with NTM"><table class="data compare"><thead><tr><th scope="col">You need to…</th><th scope="col">tmux by itself</th><th scope="col">With NTM</th></tr></thead><tbody>${ROWS.map(
          ([need, plain, ntm, to]) =>
            `<tr><th scope="row"><a href="${to}">${escape(need)}</a></th><td>${escape(plain).replace(/`(.+?)`/g, "<code>$1</code>")}</td><td>${escape(ntm).replace(/`(.+?)`/g, "<code>$1</code>")}</td></tr>`,
        ).join("")}</tbody></table></div>`,
        note: "NTM also runs agents in tmux on another machine over SSH; workflows keep track of which host each pane lives on. It is Linux- and macOS-first and local by design: there is no hosted service.",
      }),
    }) +
    section({
      id: "integrations",
      eyebrow: "Graceful degradation",
      title: "Besides your agent CLIs, *only tmux is required*.",
      kicker:
        "Each of these tools adds something when it is installed. When one is missing, NTM says so and carries on without it.",
      body: figure({
        name: "toolkit",
        todo: "Uninstall a tool and see what NTM does without it",
        kind: "source",
        source: ["tools"],
        scripted: true,
        body: `<div class="tk-bar"><p class="tk-sum" aria-live="polite"><b data-count>${TOOLS.length}</b> of ${TOOLS.length} installed</p><div class="btnrow"><button type="button" class="btn sm" data-all="on">All installed</button><button type="button" class="btn sm" data-all="off">Only tmux</button></div></div>
<ul class="tk-grid">${TOOLS.map(([n, href, area, does, without]) => {
          const [label, colour] = AREA[area]!;
          return `<li class="tk" data-on="true" style="--k:${colour}"><div class="tk-head"><span class="tk-area">${escape(label)}</span><button type="button" class="sw" aria-pressed="true" aria-label="${escape(n)} installed"><i></i></button></div><p class="tk-name"><a class="txt" href="${href}">${escape(n)}</a></p><p class="tk-with">${copy(does)}</p><p class="tk-without"><b>Without it</b> ${copy(without)}</p></li>`;
        }).join("")}</ul>
<p class="tk-core"><b>With tmux alone</b> NTM still spawns swarms, reads every pane, checks every send, runs the Claude Code policy hook, saves checkpoints, and serves robot mode and the API.</p>`,
        note: "`ntm deps -v` lists what NTM found on this machine. Each tool is detected through its adapter in internal/tools, and a missing one is reported, never treated as success.",
      }),
    }) +
    chapterClose
  );
}
