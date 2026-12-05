/**
 * Share cards: media/share/<id>.jpg (1200x630) and <id>-wide.jpg (1200x600) for the home page and
 * every chapter. Each card photographs the chapter's own figure from the running site, after the
 * figure has drawn itself, and sets it beside the chapter's headline and its facts.
 *
 * Needs a preview of a fresh build running (`bun run serve`; PORT defaults to 4321):
 *   bun src/stills.ts
 */
import { mkdirSync, readFileSync, readdirSync } from "node:fs";
import { join, resolve } from "node:path";
import { chromium, type Page } from "playwright-core";
import { api, facts, version } from "./data";
import { chapters } from "./home";
import { mark } from "./layout";
import { escape, title } from "./parts";

const root = resolve(import.meta.dir, "..");
const port = Number(process.env.PORT ?? 4321);
const site = `http://localhost:${port}/`;
const css = [
  readFileSync(join(root, "static/site.css"), "utf8"),
  readFileSync(join(root, "static/home.css"), "utf8"),
  ...readdirSync(join(root, "src/styles"))
    .filter((f) => f.endsWith(".css"))
    .map((f) => readFileSync(join(root, "src/styles", f), "utf8")),
].join("\n");

const CARD_CSS = `
html,body{margin:0;background:#07070c}
body::after{content:none}
.card{position:relative;width:1200px;height:var(--h);overflow:hidden;box-sizing:border-box;background:#07070c;font-family:var(--sans)}
.orb{position:absolute;border-radius:50%;filter:blur(70px);pointer-events:none}
.orb.a{width:620px;height:620px;right:-120px;top:-220px;background:color-mix(in srgb,var(--chapter) 30%,transparent)}
.orb.b{width:520px;height:520px;left:-200px;bottom:-300px;background:rgb(137 180 250 / .16)}
.orb.c{width:300px;height:300px;left:420px;top:180px;background:color-mix(in srgb,var(--chapter) 10%,transparent)}
.grid{position:absolute;inset:0;background-image:linear-gradient(rgb(205 214 244 / .045) 1px,transparent 1px),linear-gradient(90deg,rgb(205 214 244 / .045) 1px,transparent 1px);background-size:40px 40px;-webkit-mask-image:radial-gradient(ellipse 80% 90% at 30% 40%,#000 30%,transparent 80%);mask-image:radial-gradient(ellipse 80% 90% at 30% 40%,#000 30%,transparent 80%)}
.lcol{position:absolute;left:56px;top:50px;bottom:46px;width:510px;display:flex;flex-direction:column}
.brandline{display:flex;align-items:center;gap:12px;font:800 24px/1 var(--mono);color:#f5f7ff}
.brandline .mark{width:46px;height:38px}
.brandline .ver{margin-left:6px;padding:6px 10px;border:1px solid rgb(205 214 244 / .2);border-radius:99px;font:600 13px/1 var(--mono);letter-spacing:.04em;color:var(--soft)}
.kick2{display:flex;align-items:center;gap:10px;margin-top:34px;font:600 15px/1 var(--mono);letter-spacing:.14em;text-transform:uppercase;color:var(--chapter)}
.kick2 i{width:9px;height:9px;border-radius:2px;background:var(--chapter);box-shadow:0 0 14px var(--chapter)}
.card h1{margin:16px 0 0;font:800 var(--fs,58px)/1 var(--sans);letter-spacing:-0.045em;color:#f5f7ff;text-wrap:balance}
.card h1 em.g{font-style:normal;color:var(--chapter)}
.card.home h1 em.g{background:linear-gradient(96deg,#d2f5ce 0%,#a6e3a1 32%,#94e2d5 66%,#89dceb 100%);-webkit-background-clip:text;background-clip:text;color:transparent}
.facts2{margin-top:auto;display:grid;grid-template-columns:repeat(2,minmax(0,1fr));gap:0;border-top:1px solid rgb(205 214 244 / .14)}
.facts2 div{padding:14px 18px 0 0}
.facts2 div:nth-child(n+3){border-top:1px solid rgb(205 214 244 / .1);margin-top:12px}
.facts2 b{display:block;font:700 34px/1 var(--mono);letter-spacing:-.04em;color:var(--chapter)}
.facts2 span{display:block;margin-top:7px;font:500 14px/1.32 var(--sans);color:var(--muted);text-wrap:balance}
.facts2 code{font-size:.9em;background:none;padding:0;color:var(--soft)}
.url{position:absolute;right:44px;bottom:30px;z-index:3;display:flex;align-items:center;gap:8px;padding:9px 14px;border:1px solid rgb(205 214 244 / .16);border-radius:99px;background:rgb(11 11 18 / .82);font:600 15px/1 var(--mono);color:#f5f7ff;box-shadow:0 10px 30px -10px #000}
.url i{width:8px;height:8px;border-radius:50%;background:var(--chapter)}
.shot{position:absolute;left:620px;top:var(--top,92px);width:var(--w,680px);transform:perspective(1600px) rotateY(-11deg) rotateX(3deg) rotateZ(.4deg);transform-origin:0 50%}
.frame{position:relative;border:1px solid color-mix(in srgb,var(--chapter) 40%,rgb(205 214 244 / .2));border-radius:18px;overflow:hidden;background:#11111b;
 box-shadow:0 50px 90px -30px #000,0 0 0 1px rgb(0 0 0 / .5),0 0 120px -30px color-mix(in srgb,var(--chapter) 60%,transparent)}
.frame .bar{display:flex;align-items:center;gap:7px;height:30px;padding:0 14px;border-bottom:1px solid rgb(205 214 244 / .1);background:#181825;font:500 12px/1 var(--mono);color:var(--faint)}
.frame .bar i{width:10px;height:10px;border-radius:50%;background:rgb(205 214 244 / .16)}
.frame .bar span{margin-left:10px}
.frame img{display:block;width:100%;height:var(--ih,520px);object-fit:cover;object-position:var(--pos,left top)}
.frame::after{content:"";position:absolute;inset:0;background:linear-gradient(115deg,rgb(255 255 255 / .06),transparent 40%)}
.badge{position:absolute;z-index:3;left:584px;top:var(--btop,60px);display:flex;align-items:center;gap:9px;padding:9px 14px;border:1px solid color-mix(in srgb,var(--chapter) 45%,transparent);border-radius:99px;background:rgb(11 11 18 / .9);font:600 14px/1 var(--mono);color:#f5f7ff;box-shadow:0 14px 34px -12px #000}
.badge i{width:9px;height:9px;border-radius:50%;background:var(--chapter);box-shadow:0 0 0 4px color-mix(in srgb,var(--chapter) 22%,transparent)}
.card.home .shot{left:600px;top:70px;width:700px;transform:perspective(1800px) rotateY(-9deg) rotateX(2deg)}
.card.home .frame{border:0;background:none;box-shadow:none;overflow:visible}
.card.home .frame::after{content:none}
.card.home .frame img{height:auto;filter:drop-shadow(0 40px 60px #000) drop-shadow(0 0 80px rgb(166 227 161 / .18))}
`;

interface Job {
  id: string;
  colour: string;
  kick: string;
  headline: string;
  facts: [string, string][];
  badge: string;
  /** What to photograph, and how to get it into a state worth showing. */
  fig: string;
  prep?: (page: Page) => Promise<void>;
  home?: boolean;
  /** Where in the photograph to look, as CSS object-position. */
  pos?: string;
  size?: number;
}

const KIND: Record<string, string> = {
  live: "Runs NTM’s own Go code in your browser",
  source: "Read from NTM’s source",
  example: "A worked example you can play",
};

function card(j: Job, shot: string, wide: boolean) {
  const h = wide ? 600 : 630;
  const facts2 = j.facts
    .slice(0, 4)
    .map(([v, l]) => `<div><b>${escape(v)}</b><span>${escape(l).replace(/`(.+?)`/g, "<code>$1</code>")}</span></div>`)
    .join("");
  const fs = j.size ?? (j.headline.length > 44 ? 52 : 58);
  return `<!doctype html><html><head><meta charset="utf-8"><base href="${site}"><style>${css}${CARD_CSS}</style></head><body>
<div class="card ${j.home ? "home" : ""}" style="--chapter:${j.colour};--h:${h}px;--fs:${fs}px;--ih:${wide ? 500 : 530}px;--top:${wide ? 84 : 92}px;--pos:${j.pos ?? "left top"}">
<div class="orb a"></div><div class="orb b"></div><div class="orb c"></div><div class="grid"></div>
<div class="lcol"><div class="brandline">${mark}NTM<span class="ver">v${escape(version)}</span></div>
${j.kick ? `<p class="kick2"><i></i>${escape(j.kick)}</p>` : `<p class="kick2"><i></i>Named Tmux Manager</p>`}
<h1>${title(j.headline)}</h1><div class="facts2">${facts2}</div></div>
<div class="shot"><div class="frame">${j.home ? "" : `<div class="bar"><i></i><i></i><i></i><span>ntm-tool.com/${j.id}/</span></div>`}<img src="${shot}" alt=""></div></div>
${j.badge ? `<p class="badge"><i></i>${escape(j.badge)}</p>` : ""}
<p class="url"><i></i>ntm-tool.com${j.home ? "" : `/${j.id}/`}</p></div></body></html>`;
}

const click = (sel: string) => async (page: Page) => {
  await page.locator(sel).first().click();
};
const wait = (ms: number) => async (page: Page) => {
  await page.waitForTimeout(ms);
};
const all =
  (...steps: ((page: Page) => Promise<void>)[]) =>
  async (page: Page) => {
    for (const s of steps) await s(page);
  };

const byId = Object.fromEntries(chapters.map((c) => [c.id, c]));
const chapterJob = (id: string, fig: string, kind: string, extra: Partial<Job> = {}): Job => {
  const c = byId[id]!;
  return { id, colour: c.colour, kick: `${c.number} · ${c.label}`, headline: c.title, facts: c.facts, badge: KIND[kind] ?? "", fig, ...extra };
};

const jobs: Job[] = [
  {
    id: "home",
    colour: "#a6e3a1",
    kick: "",
    headline: "Run a swarm of coding agents *in tmux*.",
    facts: [
      [String(facts.harnesses.length), "agent CLIs, one team"],
      [String(facts.robot.commands.length), "robot commands for agents"],
      [String(api.operations), "REST operations"],
      ["0", "automatic resends after a crash"],
    ],
    badge: "",
    fig: ".stage",
    home: true,
  },
  chapterJob("spawn", "#fig-harnesses .fig-body", "source"),
  chapterJob("watch", "#fig-parser .fig-body", "live", { pos: "right top" }),
  chapterJob("send", "#fig-delivery .fig-body", "example"),
  chapterJob("assign", "#fig-graph .fig-body", "example", { prep: all(click('#fig-graph [data-act="play"]'), wait(4200)) }),
  chapterJob("protect", "#fig-policy .fig-body", "live"),
  chapterJob("recover", "#fig-crash .fig-body", "example", {
    prep: all(click('#fig-crash [data-act="run"]'), wait(2600), click('#fig-crash [data-act="crash"]'), wait(700), click('#fig-crash [data-act="resume"]'), wait(1800)),
  }),
  chapterJob("automate", "#fig-robot .fig-body", "source"),
  chapterJob("ensembles", "#fig-modes .fig-body", "source"),
  chapterJob("tmux", "#fig-toolkit .fig-body", "source", {
    prep: all(click("#fig-toolkit .tk:nth-child(3) .sw"), click("#fig-toolkit .tk:nth-child(4) .sw"), click("#fig-toolkit .tk:nth-child(7) .sw")),
  }),
];

const only = process.argv.slice(2);
const out = join(root, "media/share");
mkdirSync(out, { recursive: true });
const browser = await chromium.launch({ executablePath: process.env.CHROME ?? "/Applications/Google Chrome.app/Contents/MacOS/Google Chrome" });

/** Photographs one figure: a fresh tab per figure, so each starts from its first frame. */
async function photograph(j: Job) {
  const wideView = j.home ? 1440 : 1040;
  const page = await browser.newPage({ viewport: { width: wideView, height: 1000 }, deviceScaleFactor: 2, reducedMotion: "reduce" });
  await page.goto(site, { waitUntil: "networkidle" });
  await page.evaluate(() => document.fonts.ready);
  const el = page.locator(j.fig).first();
  await el.scrollIntoViewIfNeeded();
  await page.evaluate(() => window.scrollBy(0, -120));
  await page.locator(j.home ? "#fig-swarm" : j.fig.split(" ")[0]!).first().waitFor({ state: "visible" });
  await page.waitForFunction((sel) => {
    const fig = document.querySelector(sel)?.closest("[data-fig]");
    return !fig || fig.hasAttribute("data-ready");
  }, j.fig, { timeout: 15000 }).catch(() => {});
  // Reveal animations finish before the shutter.
  await page.evaluate(() => document.querySelectorAll(".reveal").forEach((e) => e.classList.add("in")));
  await page.waitForTimeout(j.id === "watch" || j.id === "protect" ? 2500 : 900);
  if (j.prep) await j.prep(page);
  let buf: Buffer;
  if (j.home) {
    // The window with its feed and callouts, which hang outside the stage's box.
    const box = await page.evaluate(() => {
      const els = [...document.querySelectorAll(".stage, .stage > *")];
      const r = els.map((e) => e.getBoundingClientRect());
      const x = Math.min(...r.map((b) => b.left)) - 24, y = Math.min(...r.map((b) => b.top)) - 24;
      return { x, y, width: Math.max(...r.map((b) => b.right)) + 24 - x, height: Math.max(...r.map((b) => b.bottom)) + 24 - y };
    });
    buf = await page.screenshot({ clip: box, omitBackground: true });
  } else {
    buf = await el.screenshot();
  }
  await page.close();
  return `data:image/png;base64,${buf.toString("base64")}`;
}

const unknown = only.filter((id) => !jobs.some((j) => j.id === id));
if (unknown.length) throw new Error(`no share card named ${unknown.join(", ")}; known: ${jobs.map((j) => j.id).join(", ")}`);
// Chrome is closed even when a figure fails to draw, so a failed run leaves no browser behind.
try {
  const cardPage = await browser.newPage({ viewport: { width: 1200, height: 630 }, deviceScaleFactor: 1 });
  for (const j of jobs) {
    if (only.length && !only.includes(j.id)) continue;
    const shot = await photograph(j);
    for (const wide of [false, true]) {
      await cardPage.setViewportSize({ width: 1200, height: wide ? 600 : 630 });
      await cardPage.setContent(card(j, shot, wide), { waitUntil: "networkidle" });
      await cardPage.evaluate(() => document.fonts.ready);
      await cardPage.screenshot({ path: join(out, `${j.id}${wide ? "-wide" : ""}.jpg`), type: "jpeg", quality: 90 });
    }
    console.log(`card ${j.id}`);
  }
} finally {
  await browser.close();
}
