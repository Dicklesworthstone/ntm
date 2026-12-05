import { assign, renderAssign } from "./chapters/assign";
import { automate, renderAutomate } from "./chapters/automate";
import { ensembles, renderEnsembles } from "./chapters/ensembles";
import { protect, renderProtect } from "./chapters/protect";
import { recover, renderRecover } from "./chapters/recover";
import { renderSend, send } from "./chapters/send";
import { renderSpawn, spawn } from "./chapters/spawn";
import { renderTmux, tmux } from "./chapters/tmux";
import { renderWatch, watch } from "./chapters/watch";
import { api, facts, goVersion, grouped, history, install, lines, releasesByMonth, thousands, version } from "./data";
import { blob, readmeUrl, repo } from "./layout";
import { words } from "./words";
import { arch } from "./arch";
import { searchIndex } from "./search";
import { escape, icon, title, type Chapter } from "./parts";
import { command, create, DEFAULT_COUNTS, feedHtml, stepper, swarmFallback, tally } from "./figures/_swarm-model";

const first = create(DEFAULT_COUNTS);
const firstCmd = command(first.counts);
const firstTally = tally(first);

/** The chapters in reading order, each with its renderer. */
const parts: [Chapter, () => string][] = [
  [spawn, renderSpawn],
  [watch, renderWatch],
  [send, renderSend],
  [assign, renderAssign],
  [protect, renderProtect],
  [recover, renderRecover],
  [automate, renderAutomate],
  [ensembles, renderEnsembles],
  [tmux, renderTmux],
];
export const chapters = parts.map(([c]) => c);

export const homeNav = chapters
  .map((c) => `<a href="#${c.id}" data-spy="${c.id}" style="--chapter:${c.colour}"><span class="joint" aria-hidden="true"></span>${c.short}</a>`)
  .join("");

/** The hero's index: each thing NTM does, linked to the chapter that shows it. */
const HERO_POINTS: [Chapter, string][] = [
  [spawn, "mixed swarms, one command"],
  [watch, "every pane read for state"],
  [send, "verified, never doubled"],
  [assign, "next task from the graph"],
  [protect, "risky commands blocked"],
  [recover, "safe resume after a crash"],
];

const releaseCount = history.releases.length;
const cadence = releasesByMonth();
const cadenceMax = Math.max(1, ...cadence.map(([, n]) => n));
const monthShort = (ym: string) => new Date(`${ym}-15T12:00:00Z`).toLocaleDateString("en-US", { month: "short", timeZone: "UTC" });
const month = (iso: string) => new Date(`${iso}T12:00:00Z`).toLocaleDateString("en-US", { month: "long", year: "numeric", timeZone: "UTC" });

const copyButton = (text: string, label: string) =>
  `<button type="button" class="copy" data-copy="${escape(text)}" aria-label="${escape(label)}">${icon("copy")}<span>Copy</span></button>`;

const hero = () => `
<section class="hero" aria-labelledby="hero-title" id="fig-swarm" data-fig="swarm">
<div class="hero-grid wrap">
<div class="hero-copy"><p class="pill"><span class="joint on" aria-hidden="true"></span>Open source<i></i>v${escape(version)}<i></i>Linux and macOS</p>
<h1 class="d1" id="hero-title"><span>Run a swarm</span> <span>of coding agents</span> <span><em class="g">in tmux</em>.</span></h1>
<p class="lede">NTM runs Claude Code, Codex, Grok Build and nine other coding-agent CLIs as one team in tmux. It reads every pane, hands each idle agent its next task, keeps agents off each other’s files, and picks up where it left off after a crash.</p>
<ul class="hero-points" aria-label="What NTM does">${HERO_POINTS.map(([c, v]) => `<li style="--chapter:${c.colour}"><a href="#${c.id}"><b>${c.short}</b><span>${v}</span></a></li>`).join("")}</ul>
<div class="cta"><a class="btn go" href="#spawn">See how it works${icon("down")}</a><a class="btn" href="${repo}">${icon("star")}Star on GitHub</a></div>
<div class="oneliner"><code><span class="c">$</span> curl -fsSL …/install.sh | bash -s -- --easy-mode</code>${copyButton(install, "Copy the install command")}</div></div>
<div class="stage"><div class="screen" aria-label="A simulated NTM session: a tmux window split into one pane per agent, each titled with its type, number and Agent Mail name, and a status line underneath.">${swarmFallback()}</div>
<div class="feed" aria-hidden="true"><p class="feed-head"><span class="joint on"></span>Activity<small>ntm --robot-events</small></p><ol data-feed>${feedHtml(first)}</ol></div>
<p class="callout c-read" aria-hidden="true"><i></i><span><b>DO_NOT_INTERRUPT</b> read from the screen</span></p>
<p class="callout c-send" aria-hidden="true"><i></i><span><b>delivered</b> checked on screen after Enter</span></p></div>
</div>
<div class="wrap console-wrap"><div class="console">
<div class="console-mix"><p class="micro">Compose the swarm</p><div class="steppers">${stepper("cc", "Claude Code", first.counts.cc)}${stepper("cod", "Codex", first.counts.cod)}${stepper("grok", "Grok Build", first.counts.grok)}${stepper("omp", "Oh My Pi", first.counts.omp)}</div></div>
<div class="console-cmd"><p class="micro">The command</p><div class="cmdline"><code data-cmd>${words(escape(firstCmd))}</code>${copyButton(firstCmd, "Copy the spawn command")}</div><p class="micro">ntm --robot-terse</p><code class="terse" data-terse aria-live="off">${escape(firstTally.terse)}</code></div>
<div class="console-out"><p class="tally"><b data-n="working">${firstTally.working}</b> working <span class="sep"></span> <b data-n="idle">${firstTally.idle}</b> idle <span class="sep"></span> <b data-n="limited" class="warn">${firstTally.limited}</b> rate limited</p><div class="tallybar" aria-hidden="true"><i data-bar="working" style="width:${(firstTally.working / first.panes.length) * 100}%"></i><i data-bar="idle" style="width:${(firstTally.idle / first.panes.length) * 100}%"></i><i data-bar="limited"></i></div><p class="tallykeys"><span><b data-n="done">${firstTally.done}</b> tasks closed</span><span><b data-n="ready">${firstTally.ready}</b> ready</span></p></div>
<button type="button" class="console-pause" data-pause aria-label="Pause the simulation" aria-pressed="false"><span class="on">${icon("pause")}</span><span class="off">${icon("play")}</span></button>
</div>
<p class="console-note">A simulated session. Pane titles, Agent Mail names, states and the status line follow NTM’s formats; the agents’ output and the activity feed are illustrative. Change the mix and the window re-tiles. When an agent goes idle it is handed the next ready task.</p></div>
</section>
<div class="wrap"><ul class="stats">${stats()
  .map(([n, label, note, to]) => `<li><a href="${to}"><b>${n}</b><strong>${label}</strong><span>${note}</span></a></li>`)
  .join("")}</ul></div>${arch()}`;

const stats = (): [string, string, string, string][] => [
  [String(facts.harnesses.length), "agent CLIs", "Claude Code, Codex, Gemini, Antigravity, Grok Build, OpenCode, Oh My Pi, Pi, Cursor, Windsurf, Aider and Ollama.", "#harnesses"],
  [String(facts.robot.commands.length), "robot commands", "One JSON envelope and three exit codes across all of them.", "#robot"],
  [String(api.operations), "REST operations", `OpenAPI ${api.openapi}, generated from the router that <code>ntm serve</code> runs.`, "#api"],
  ["0", "automatic resends", "A prompt whose delivery is uncertain after a crash waits for you to check the pane.", "#crash"],
  ["1", "Go binary", "Pure Go with no cgo. Besides your agent CLIs it needs only tmux; the other tools are optional.", "#integrations"],
  [thousands(lines.tests), "lines of tests", `${(lines.tests / lines.code).toFixed(1)} lines of test for every line of code, in ${grouped(lines.testFuncs)} test functions.`, `${repo}/tree/main/e2e`],
];

const close = () => `
<section class="libcta" id="install" aria-labelledby="install-title"><div class="lattice" aria-hidden="true"></div><div class="wrap"><div class="reveal">
<p class="kick"><span class="joint on" aria-hidden="true"></span>Install</p>
<h2 class="d2" id="install-title">${title("Install it and *start a swarm*.")}</h2>
<p class="lede">NTM needs tmux and whichever agent CLIs you want to run. ${escape(facts.harnesses.length === 12 ? "All twelve" : `All ${facts.harnesses.length}`)} harnesses are built in; Beads, bv, Agent Mail, CASS and the rest add features when they are installed and stay out of the way when they are not. <code>ntm deps -v</code> tells you what it found.</p>
<div class="installs">
<div class="install-main"><p class="micro">Install script (Linux, macOS)</p><div class="cmdline big"><code>${words(escape(install))}</code>${copyButton(install, "Copy the install command")}</div></div>
<div class="install-alt"><p class="micro">Homebrew</p><div class="cmdline"><code>brew install dicklesworthstone/tap/ntm</code>${copyButton("brew install dicklesworthstone/tap/ntm", "Copy the Homebrew command")}</div></div>
<div class="install-alt"><p class="micro">Docker</p><div class="cmdline"><code>${words("docker run --rm -it ghcr.io/dicklesworthstone/ntm:1")}</code>${copyButton("docker run --rm -it ghcr.io/dicklesworthstone/ntm:1", "Copy the Docker command")}</div></div>
<div class="install-alt"><p class="micro">From source (Go ${escape(goVersion)})</p><div class="cmdline"><code>${words(`git clone ${repo}.git &amp;&amp; cd ntm &amp;&amp; go install ./cmd/ntm`)}</code>${copyButton(`git clone ${repo}.git && cd ntm && go install ./cmd/ntm`, "Copy the build-from-source commands")}</div></div>
</div>
<pre class="install" tabindex="0" aria-label="A first session, command by command"><code><span class="c"># Shell integration, then check what NTM can see</span>
eval "$(ntm shell zsh)"
ntm deps -v

<span class="c"># A project directory and a mixed swarm in it</span>
ntm quick payments --template=go
ntm spawn payments --cc=2 --cod=1 --grok=1

<span class="c"># Watch it, and give it something to do</span>
ntm dashboard payments
ntm send payments --cc "Map the auth layer and propose a refactor plan."

<span class="c"># What an agent would call instead</span>
ntm --robot-snapshot</code></pre>
<div class="cta"><a class="btn go" href="${repo}">${icon("star")}Star on GitHub</a><a class="btn" href="${readmeUrl}">Read the README${icon("right")}</a><a class="btn" href="${repo}/releases">Releases${icon("out")}</a></div>
<div class="ship reveal"><div class="ship-head"><p class="ship-n"><b>${releaseCount}</b> releases</p><p class="ship-sub">in ${cadence.length} months, across ${grouped(history.commits)} commits. v${escape(version)} is current.</p><a class="more" href="${blob("CHANGELOG.md")}">Read the changelog${icon("right")}</a></div>
<ol class="ship-bars" aria-label="Releases per month">${cadence
  .map(([m, n], i) => `<li style="--h:${(n / cadenceMax) * 100}%"${i === cadence.length - 1 ? ' class="now"' : ""}><b>${n}</b><i aria-hidden="true"></i><span><abbr title="${escape(month(`${m}-15`))}">${escape(monthShort(m))}</abbr>${m.endsWith("-01") || i === 0 ? `<small>${m.slice(0, 4)}</small>` : ""}</span></li>`)
  .join("")}</ol></div>
<p class="fine">Facts on this page were read from commit <a class="txt" href="${repo}/commit/${history.commit}"><code>${escape(history.commit)}</code></a> (${escape(history.date)}) when the site was built.</p>
</div></div></section>`;

/** The search palette: opened with the header button, "/" or Ctrl/Cmd+K. */
const palette = () => `<dialog class="pal" aria-label="Search the site"><div class="pal-box"><div class="pal-in">${icon("search")}<input type="search" placeholder="Search chapters, robot commands, agents, modes…" autocomplete="off" spellcheck="false" aria-label="Search the site" data-pal-q role="combobox" aria-expanded="true" aria-controls="pal-list" aria-autocomplete="list"><button type="button" class="pal-x" data-pal-close aria-label="Close search"><kbd>esc</kbd><span>Cancel</span></button></div>
<ul class="pal-list" id="pal-list" role="listbox" aria-label="Results" data-pal-list></ul><p class="pal-foot"><span><kbd>↑</kbd><kbd>↓</kbd> move</span><span><kbd>↵</kbd> open</span><span data-pal-count></span></p></div></dialog>${searchIndex(chapters)}`;

export function home() {
  return hero() + parts.map(([, render]) => render()).join("") + close() + palette();
}
