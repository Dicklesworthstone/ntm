import { api, facts, history, version } from "./data";
import { icon, type ICONS } from "./parts";
import { blob, escape, host, origin, readmeUrl, repo } from "./site";

export { blob, escape, host, origin, readmeUrl, repo, tree } from "./site";

/** The mark: a tmux window split three ways over a status line. site.js changes what each pane is doing as the page scrolls. */
export const mark = `<svg class="mark" viewBox="0 0 40 32" aria-hidden="true"><rect class="win" x="1.5" y="1.5" width="37" height="29" rx="5"/><path class="split" d="M19 1.5v21.5M19 12.2h19.5M1.5 23h37"/><path class="status" d="M6 26.8h8"/><path class="status dim" d="M17 26.8h3"/><circle class="pane" data-pane="0" cx="10.2" cy="12.3" r="2.6"/><circle class="pane" data-pane="1" cx="28.7" cy="6.9" r="2.1"/><circle class="pane" data-pane="2" cx="28.7" cy="17.7" r="2.1"/></svg>`;

export interface Shell {
  title: string;
  path: string;
  body: string;
  description?: string;
  /** The middle of the header: the chapters of the home page, or the site's sections. */
  nav?: string;
  head?: string;
  solid?: boolean;
  /** The id the page opens at: a chapter's own page is the whole site, scrolled to the chapter. */
  start?: string;
  share: { src: string; wide?: string; alt: string };
  version: (file: string) => string;
}

export const tagline =
  "Run Claude Code, Codex, Grok Build and nine more coding agents as one team in tmux: live pane state, tasks from a dependency graph, file reservations, crash-safe resume and a JSON API.";

const site = (path: string) =>
  [
    ["/", "Overview"],
    [readmeUrl, "README"],
    [`${repo}/releases`, "Releases"],
  ]
    .map(([to, label]) => `<a href="${to}"${path === to ? ' aria-current="page"' : ""}><span class="joint" aria-hidden="true"></span>${label}</a>`)
    .join("");

/**
 * Below 1180px the header has no room for the chapters, so a tab bar at the bottom of the screen holds four
 * of them and a sheet with the rest. On the home page (and each chapter's page, the same document) the tabs
 * are chapters, marked as they are read; elsewhere they are the site's own pages.
 */
const tab = (to: string, label: string, glyph: keyof typeof ICONS, spy?: string) =>
  `<a href="${to}"${spy ? ` data-spy="${spy}"` : ""}>${icon(glyph)}<span>${label}</span></a>`;
function tabbar(o: Shell) {
  // The live console under the hero, once the page has one, takes the first tab.
  const tabs = o.nav
    ? (o.body.includes('id="live"') ? tab("#live", "Live", "bolt") : tab("#spawn", "Spawn", "panes", "spawn")) +
      tab("#watch", "Watch", "eye", "watch") +
      tab("#protect", "Protect", "shield", "protect") +
      tab("#automate", "Automate", "robot", "automate")
    : tab("/", "Overview", "panes") + tab(readmeUrl, "README", "receipt") + tab(`${repo}/releases`, "Releases", "branch");
  const sheet = o.nav ? o.nav + site("") : site(o.path);
  return `<nav class="tabbar" aria-label="${o.nav ? "Chapters" : "Site"}">${tabs}<details class="menu"><summary aria-label="All chapters and links">${icon("menu")}<span>More</span></summary><nav aria-label="Menu">${sheet}<a class="btn go" href="${repo}">GitHub${icon("out")}</a></nav></details></nav>`;
}

/** The footer's first line reads like tmux's status line: the session, what this page was built from, and NTM in numbers. */
const statusLine = () =>
  `<div class="statusline"><span class="sl-sess"><b>[ntm]</b> 0:ntm-tool.com*</span><span class="sl-build"><i aria-hidden="true"></i>Built from <a href="${repo}/commit/${history.commit}"><code>${escape(history.commit)}</code></a> · ${escape(history.date)}</span><span class="sl-nums">v${escape(version)}<i aria-hidden="true">│</i>${facts.harnesses.length} agent CLIs<i aria-hidden="true">│</i>${facts.robot.commands.length} robot commands<i aria-hidden="true">│</i>${api.operations} REST operations</span></div>`;

export function shell(o: Shell) {
  const description = o.description ?? tagline;
  const full = o.path === "/" ? o.title : `${o.title} · NTM`;
  return `<!doctype html><html lang="en"><head><meta charset="utf-8"><meta name="viewport" content="width=device-width, initial-scale=1, viewport-fit=cover"><meta name="theme-color" content="#020a05"><title>${escape(full)}</title><meta name="description" content="${escape(description)}">${o.path === "/404/" ? '<meta name="robots" content="noindex">' : `<link rel="canonical" href="${origin + o.path}">`}<meta property="og:type" content="website"><meta property="og:site_name" content="NTM"><meta property="og:title" content="${escape(full)}"><meta property="og:description" content="${escape(description)}"><meta property="og:url" content="${host + o.path}"><meta property="og:image" content="${host + o.share.src}"><meta property="og:image:type" content="image/jpeg"><meta property="og:image:width" content="1200"><meta property="og:image:height" content="630"><meta property="og:image:alt" content="${escape(o.share.alt)}"><meta name="twitter:card" content="summary_large_image"><meta name="twitter:title" content="${escape(full)}"><meta name="twitter:description" content="${escape(description)}"><meta name="twitter:image" content="${host + (o.share.wide ?? o.share.src)}"><meta name="twitter:image:alt" content="${escape(o.share.alt)}"><link rel="icon" href="/icon.svg" type="image/svg+xml"><link rel="preload" href="/fonts/inter-latin.woff2" as="font" type="font/woff2" crossorigin><link rel="preload" href="/fonts/mono-latin.woff2" as="font" type="font/woff2" crossorigin><link rel="stylesheet" href="${o.version("/site.css")}">${o.head ?? ""}<script type="module" src="${o.version("/site.js")}"></script></head>
<body class="${o.solid ? "solid" : ""}"${o.start ? ` data-start="${o.start}"` : ""}><a class="skip" href="#${o.start ?? "main"}">Skip to content</a><header class="top"><div class="bar"><a href="/" class="brand" aria-label="NTM, home">${mark}<span>NTM</span></a><nav class="chapters" aria-label="${o.nav ? "Chapters" : "Site"}">${o.nav ?? site(o.path)}</nav><div class="tools">${o.nav ? `<button type="button" class="btn sm ghost srch" data-search aria-label="Search the site" aria-keyshortcuts="/ Control+K Meta+K">${icon("search")}<span>Search</span><kbd>/</kbd></button>` : ""}<a class="btn sm ghost inst" href="/#install">Install</a><a class="btn go sm" href="${repo}">GitHub${icon("out")}</a></div></div><span class="progress" aria-hidden="true"><i></i></span></header>${tabbar(o)}
<main id="main">${o.body}</main><footer class="end"><div class="wrap">${statusLine()}<div class="end-row"><a href="/" class="brand">${mark}<span>NTM</span></a><span>Named Tmux Manager. Open source under the <a class="txt" href="${blob("LICENSE")}">MIT license with the OpenAI/Anthropic rider</a>.</span><a href="${readmeUrl}">README</a><a href="${blob("CHANGELOG.md")}">Changelog</a><a href="${blob("ARCHITECTURE.md")}">Architecture</a><a href="${repo}">GitHub</a></div></div></footer></body></html>`;
}
