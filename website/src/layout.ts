import { icon } from "./parts";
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
  "NTM runs Claude Code, Codex, Grok Build and nine other coding-agent CLIs side by side in named tmux panes, reads every pane to know what each agent is doing, hands out work from a dependency graph, keeps agents off each other's files, and exposes all of it as JSON for scripts and other agents.";

const site = (path: string) =>
  [
    ["/", "Overview"],
    [readmeUrl, "README"],
    [`${repo}/releases`, "Releases"],
  ]
    .map(([to, label]) => `<a href="${to}"${path === to ? ' aria-current="page"' : ""}><span class="joint" aria-hidden="true"></span>${label}</a>`)
    .join("");

export function shell(o: Shell) {
  const description = o.description ?? tagline;
  const full = o.path === "/" ? o.title : `${o.title} · NTM`;
  return `<!doctype html><html lang="en"><head><meta charset="utf-8"><meta name="viewport" content="width=device-width, initial-scale=1, viewport-fit=cover"><meta name="theme-color" content="#0b0b12"><title>${escape(full)}</title><meta name="description" content="${escape(description)}">${o.path === "/404/" ? '<meta name="robots" content="noindex">' : `<link rel="canonical" href="${origin + o.path}">`}<meta property="og:type" content="website"><meta property="og:site_name" content="NTM"><meta property="og:title" content="${escape(full)}"><meta property="og:description" content="${escape(description)}"><meta property="og:url" content="${host + o.path}"><meta property="og:image" content="${host + o.share.src}"><meta property="og:image:type" content="image/jpeg"><meta property="og:image:width" content="1200"><meta property="og:image:height" content="630"><meta property="og:image:alt" content="${escape(o.share.alt)}"><meta name="twitter:card" content="summary_large_image"><meta name="twitter:title" content="${escape(full)}"><meta name="twitter:description" content="${escape(description)}"><meta name="twitter:image" content="${host + (o.share.wide ?? o.share.src)}"><meta name="twitter:image:alt" content="${escape(o.share.alt)}"><link rel="icon" href="/icon.svg" type="image/svg+xml"><link rel="preload" href="/fonts/inter-latin.woff2" as="font" type="font/woff2" crossorigin><link rel="preload" href="/fonts/mono-latin.woff2" as="font" type="font/woff2" crossorigin><link rel="stylesheet" href="${o.version("/site.css")}">${o.head ?? ""}<script type="module" src="${o.version("/site.js")}"></script></head>
<body class="${o.solid ? "solid" : ""}"${o.start ? ` data-start="${o.start}"` : ""}><a class="skip" href="#${o.start ?? "main"}">Skip to content</a><header class="top"><div class="bar"><a href="/" class="brand" aria-label="NTM, home">${mark}<span>NTM</span></a><nav class="chapters" aria-label="${o.nav ? "Chapters" : "Site"}">${o.nav ?? site(o.path)}</nav><div class="tools">${o.nav ? `<button type="button" class="btn sm ghost srch" data-search aria-label="Search the site" aria-keyshortcuts="/ Control+K Meta+K">${icon("search")}<span>Search</span><kbd>/</kbd></button>` : ""}<a class="btn sm ghost inst" href="/#install">Install</a><a class="btn go sm" href="${repo}">GitHub${icon("out")}</a><details class="menu"><summary aria-label="Menu">${icon("menu")}</summary><nav aria-label="Menu">${o.nav ? o.nav + site("") : site(o.path)}<a class="btn go" href="${repo}">GitHub${icon("out")}</a></nav></details></div></div><span class="progress" aria-hidden="true"><i></i></span></header>
<main id="main">${o.body}</main><footer class="end"><div class="wrap"><a href="/" class="brand">${mark}<span>NTM</span></a><span>Named Tmux Manager. Open source under the MIT license with the OpenAI/Anthropic rider.</span><a href="${readmeUrl}">README</a><a href="${blob("CHANGELOG.md")}">Changelog</a><a href="${blob("ARCHITECTURE.md")}">Architecture</a><a href="${repo}">GitHub</a></div></footer></body></html>`;
}
