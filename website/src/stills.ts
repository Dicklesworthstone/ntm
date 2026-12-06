/**
 * Share cards: media/share/<id>.jpg (1200x630, for Open Graph) and <id>-wide.jpg (1200x600, for X) for the
 * home page and every chapter. Each card photographs the chapter's own figure from the running site, after the
 * figure has drawn itself and NTM's Go has answered in it, and sets the photograph in a bolted panel beside the
 * chapter's headline and two of its numbers. The home card sets the hero's tmux window beside the live console.
 *
 * A feed shows a card about 500 px wide, so every word on the card itself is set to read at that size; the
 * photograph is there to be recognised, and reads in full when the card opens at 1200 px.
 *
 * Needs a fresh build being served (`bun run build`, then `bun run serve`; PORT defaults to 4321):
 *   bun src/stills.ts               every card
 *   bun src/stills.ts watch send    only these
 * Then build again: the build copies media/ into out/ and stamps each page's og:image with its card's hash.
 */
import { mkdirSync, readFileSync, readdirSync } from "node:fs";
import { join, resolve } from "node:path";
import { chromium, type Page } from "playwright-core";
import { chapters } from "./home";
import { mark } from "./layout";
import { escape, icon, title, type ICONS } from "./parts";
import { cardFacts, homeFacts } from "./share";

const root = resolve(import.meta.dir, "..");
const port = Number(process.env.PORT ?? 4321);
const site = `http://localhost:${port}/`;
// The site's own tokens, fonts and mark; the card draws everything else itself.
const siteCss = readFileSync(join(root, "static/site.css"), "utf8");
// Figures with a script of their own, which mark themselves data-ready once it has started.
const scripted = new Set(
  readdirSync(join(root, "src/figures"))
    .filter((f) => f.endsWith(".ts") && !f.startsWith("_") && f !== "lib.ts" && !f.endsWith(".test.ts"))
    .map((f) => f.slice(0, -3)),
);

const CARD_CSS = `
html,body{margin:0;background:var(--ink)}
body::after{content:none}
.card{position:relative;width:1200px;height:var(--h);overflow:hidden;font-family:var(--sans);color:var(--text);
 background:
  radial-gradient(760px 520px at 86% 4%,rgb(34 197 94 / .17),transparent 70%),
  radial-gradient(640px 460px at -4% 104%,color-mix(in srgb,var(--chapter) 13%,transparent),transparent 70%),
  radial-gradient(520px 340px at 26% -6%,rgb(74 222 128 / .08),transparent 70%),
  var(--ink)}
.card::before{content:"";position:absolute;inset:0;background-image:linear-gradient(rgb(134 239 172 / .055) 1px,transparent 1px),linear-gradient(90deg,rgb(134 239 172 / .055) 1px,transparent 1px);background-size:40px 40px;background-position:-1px -1px;
 -webkit-mask-image:radial-gradient(ellipse 62% 78% at 24% 46%,#000 25%,transparent 78%);mask-image:radial-gradient(ellipse 62% 78% at 24% 46%,#000 25%,transparent 78%)}
.card::after{content:"";position:absolute;inset:0;pointer-events:none;box-shadow:inset 0 0 140px 30px rgb(0 0 0 / .55)}
.bolt{position:absolute;z-index:4;width:16px;height:16px;background:var(--bolt) 0 0/16px no-repeat}
.bolt.tl{left:16px;top:16px}.bolt.tr{right:16px;top:16px}.bolt.bl{left:16px;bottom:16px}.bolt.br{right:16px;bottom:16px}

.lcol{position:absolute;z-index:2;left:60px;top:46px;bottom:38px;width:486px;display:flex;flex-direction:column}
.brand{display:flex;align-items:center;gap:14px;margin:0;font:800 32px/1 var(--mono);letter-spacing:.01em;color:var(--head)}
.brand .mark{width:52px;height:42px;overflow:visible}
.brand .mark .win,.brand .mark .split{stroke-width:2.4}
.url{display:flex;align-items:center;margin:0 0 0 auto;font:700 22px/1 var(--mono);letter-spacing:0;color:var(--head)}
.url i{width:9px;height:9px;margin-right:11px;border-radius:50%;background:var(--accent);box-shadow:0 0 0 4px rgb(74 222 128 / .2),0 0 16px var(--accent)}
.url span{color:var(--accent)}
.kick{display:flex;align-items:center;gap:12px;margin:30px 0 0;font:800 20px/1 var(--sans);letter-spacing:.22em;text-transform:uppercase;color:var(--accent)}
.kick::before{content:"";width:34px;height:2px;background:currentColor;opacity:.6}
.kick b{font:800 21px/1 var(--mono);letter-spacing:.06em;color:var(--chapter)}
.kick svg{width:24px;height:24px;color:var(--chapter)}
.card h1{margin:16px 0 0;font:900 var(--fs,68px)/.98 var(--sans);letter-spacing:-.045em;color:var(--head);text-wrap:balance}
.card h1 em.g{font-style:normal;color:var(--accent)}
.card.home h1 em.g{background:linear-gradient(rgb(34 197 94 / .6),rgb(34 197 94 / .6)) 0 94%/100% .075em no-repeat}
.stats{margin:auto 0 0;padding-top:20px;display:grid;grid-template-columns:auto 1fr;column-gap:22px}
.stats dt,.stats dd{margin:0;padding:13px 0 11px;border-top:1px solid var(--line-2)}
.stats dt{font:900 54px/1 var(--sans);letter-spacing:-.045em;color:var(--head);font-variant-numeric:tabular-nums}
.stats dt::after{content:"";display:block;width:28px;height:4px;margin-top:8px;border-radius:2px;background:var(--chapter)}
.stats dd{align-self:stretch;display:flex;align-items:center;font:600 23px/1.25 var(--sans);letter-spacing:-.01em;color:var(--soft)}
.stats dd span{text-wrap:balance}
.stats dd code{font:600 .86em var(--mono);color:var(--head)}

.panel{position:absolute;z-index:2;left:590px;right:40px;top:40px;bottom:40px;margin:0;border:1px solid color-mix(in srgb,var(--chapter) 30%,rgb(74 222 128 / .16));border-radius:24px;overflow:hidden;
 background:linear-gradient(90deg,color-mix(in srgb,var(--chapter) 85%,transparent),transparent) 0 0/52% 2px no-repeat,var(--glass-2);
 box-shadow:0 40px 90px -30px #000,0 0 0 1px rgb(0 0 0 / .6),0 0 140px -40px color-mix(in srgb,var(--chapter) 70%,transparent)}
.panel::before{content:"";position:absolute;z-index:3;inset:10px;pointer-events:none;background:var(--bolt) 0 0/13px no-repeat,var(--bolt) 100% 0/13px no-repeat,var(--bolt) 0 100%/13px no-repeat,var(--bolt) 100% 100%/13px no-repeat}
.panel::after{content:"";position:absolute;z-index:3;top:0;left:50%;width:150px;height:10px;transform:translateX(-50%);opacity:.5;background:var(--stitch) 50% 0/20px 10px repeat-x}
.panel header{display:flex;align-items:center;gap:14px;height:54px;padding:0 34px;border-bottom:1px solid var(--line-2);background:rgb(2 10 5 / .55)}
.panel header code{font:700 21px/1 var(--mono);color:var(--head);white-space:nowrap}
.panel header code span{color:var(--accent);margin-right:10px}
.panel header .dots{display:flex;gap:7px;margin-left:auto}
.panel header .dots i{width:10px;height:10px;border-radius:50%;background:rgb(134 239 172 / .16)}
.panel .view{position:absolute;top:55px;left:0;right:0;bottom:0;padding:14px 16px 24px}
.panel .view img{display:block;width:100%;height:100%;object-fit:contain;object-position:center}
.tag{position:absolute;z-index:5;right:66px;bottom:21px;display:flex;align-items:center;gap:11px;margin:0;padding:10px 17px;border:1px solid rgb(74 222 128 / .36);border-radius:99px;background:rgb(2 10 5 / .95);box-shadow:0 14px 34px -10px #000;font:800 16px/1 var(--sans);letter-spacing:.14em;text-transform:uppercase;color:#86efac;white-space:nowrap}
.tag i{width:8px;height:8px;border-radius:50%;background:var(--accent);box-shadow:0 0 0 3px rgb(74 222 128 / .2),0 0 12px var(--accent)}

.duo{position:absolute;z-index:2;left:580px;right:0;top:0;bottom:0}
.duo img{position:absolute;display:block;border-radius:18px}
.duo .back{right:34px;top:26px;width:566px;filter:drop-shadow(0 30px 50px #000)}
.duo .front{left:0;bottom:36px;width:470px;border:1px solid rgb(74 222 128 / .3);box-shadow:0 40px 80px -20px #000,0 0 0 1px rgb(0 0 0 / .6),0 0 120px -30px rgb(34 197 94 / .55)}
`;

interface Shot {
  /** What to photograph: a figure's body, or for the home page the hero's window or the live console. */
  sel: string;
  /** Selectors inside it whose joint box is kept; all of it when absent. */
  clip?: string[];
  /** The width the page is laid out at. Figures reflow, so this sets the photograph's shape. */
  vw?: number;
  /** Gets the figure into a state worth showing, once it has drawn itself. */
  prep?: (page: Page) => Promise<void>;
  /** Keeps the page's background out of the photograph, for a window whose callouts hang outside its box. */
  bare?: boolean;
}

interface Job {
  id: string;
  colour: string;
  /** The eyebrow: the chapter's number, icon and name. */
  number?: string;
  glyph?: keyof typeof ICONS;
  kick: string;
  headline: string;
  stats: [value: string, label: string][];
  shots: Shot[];
}

interface Photo {
  src: string;
  /** The figure's section eyebrow, a command where there is one, and the figure's own tag ("Runs NTM in your browser"). */
  label: string;
  tag: string;
}

function card(j: Job, photos: Photo[], wide: boolean) {
  const stats = j.stats.map(([v, l]) => `<dt>${escape(v)}</dt><dd><span>${escape(l).replace(/`(.+?)`/g, "<code>$1</code>")}</span></dd>`).join("");
  const kick = j.number
    ? `<p class="kick"><b>${escape(j.number)}</b>${j.glyph ? icon(j.glyph) : ""}${escape(j.kick)}</p>`
    : `<p class="kick">${escape(j.kick)}</p>`;
  const [p] = photos;
  const right =
    photos.length > 1
      ? `<div class="duo"><img class="back" src="${photos[0]!.src}" alt=""><img class="front" src="${photos[1]!.src}" alt=""></div>`
      : `<figure class="panel"><header><code>${p!.label.startsWith("ntm") ? "<span>$</span>" : ""}${escape(p!.label)}</code><p class="dots"><i></i><i></i><i></i></p></header><div class="view"><img src="${p!.src}" alt=""></div></figure>${p!.tag ? `<p class="tag"><i></i>${escape(p!.tag)}</p>` : ""}`;
  return `<!doctype html><html><head><meta charset="utf-8"><base href="${site}"><style>${siteCss}${CARD_CSS}</style></head><body>
<div class="card${j.number ? "" : " home"}" style="--chapter:${j.colour};--h:${wide ? 600 : 630}px">
<i class="bolt tl"></i><i class="bolt tr"></i><i class="bolt bl"></i><i class="bolt br"></i>
<div class="lcol"><p class="brand">${mark}NTM<span class="url"><i></i>ntm-tool.com${j.number ? `<span>/${escape(j.id)}</span>` : ""}</span></p>${kick}
<h1>${title(j.headline)}</h1><dl class="stats">${stats}</dl></div>
${right}</div></body></html>`;
}

const click = (sel: string) => async (page: Page) => {
  await page.locator(sel).first().click();
};
const wait = (ms: number) => async (page: Page) => {
  await page.waitForTimeout(ms);
};
const until = (test: string) => async (page: Page) => {
  await page.waitForFunction(test, undefined, { timeout: 20000 });
};
const all =
  (...steps: ((page: Page) => Promise<void>)[]) =>
  async (page: Page) => {
    for (const s of steps) await s(page);
  };

const byId = Object.fromEntries(chapters.map((c) => [c.id, c]));
const chapterJob = (id: string, shot: Shot, extra: Partial<Job> = {}): Job => {
  const c = byId[id]!;
  return { id, colour: c.colour, number: c.number, glyph: c.icon, kick: c.label, headline: c.title, stats: cardFacts(c), shots: [shot], ...extra };
};

const jobs: Job[] = [
  {
    id: "home",
    colour: "#4ade80",
    kick: "Named Tmux Manager",
    headline: "Run a swarm of coding agents *in tmux*.",
    stats: homeFacts(),
    shots: [
      // The tmux window and its DO_NOT_INTERRUPT callout; the console covers the rest.
      { sel: ".stage", clip: [".screen", ".c-read"], vw: 1440, bare: true },
      // The console's shortest tab, so all of it fits: a hidden hard reset, and NTM's verdict on it.
      {
        sel: "#fig-theater",
        vw: 1040,
        prep: all(click("#th-tab-policy"), until(`document.querySelector("#th-policy [data-time]")?.dataset.state === "live"`), wait(300)),
      },
    ],
  },
  // Each width below is the one at which the figure's own layout comes out about as wide as it is tall, so it
  // fills the panel at the largest scale.
  chapterJob("spawn", { sel: "#fig-spawn-cmd .fig-body", clip: [".an"], vw: 820 }),
  chapterJob("watch", { sel: "#fig-parser .fig-body", clip: [".rp-strip", ".parser"] }),
  chapterJob("send", { sel: "#fig-delivery .fig-body", clip: [".delivery"] }),
  chapterJob("assign", {
    sel: "#fig-graph .fig-body",
    clip: [".wg-bar", ".wg-legend", ".wg-lane-box"],
    // Three rounds in, one Step at a time: agents on both epics, work in the lanes, and the same picture every run.
    prep: all(...[1, 2, 3].flatMap(() => [click('#fig-graph [data-act="step"]'), wait(700)])),
  }),
  chapterJob("protect", { sel: "#fig-policy .fig-body", clip: [".cmd-input", ".pz-grid"], vw: 820 }),
  chapterJob("recover", {
    sel: "#fig-crash .fig-body",
    vw: 900,
    // Crash while the third step's prompt is recorded as sending, so resume keeps two steps, holds one and runs two.
    prep: all(
      click('#fig-crash [data-act="run"]'),
      until(`document.querySelectorAll("#fig-crash .pstep")[2]?.classList.contains("live")`),
      click('#fig-crash [data-act="crash"]'),
      click('#fig-crash [data-act="resume"]'),
      wait(400),
    ),
  }),
  // The exit codes, the envelope, and the command explorer's search and filters.
  chapterJob("automate", { sel: "#fig-robot .fig-body", clip: [".ct", ".ex-bar", ".explorer > .presets"], vw: 680 }),
  chapterJob("ensembles", { sel: "#fig-modes .fig-body", clip: [".ens"], vw: 900 }),
  chapterJob("tmux", { sel: "#fig-toolkit .fig-body", clip: [".tk-bar", ".hub-grid", ".hub-legend"], vw: 1200 }),
];

const only = process.argv.slice(2);
const unknown = only.filter((id) => !jobs.some((j) => j.id === id));
if (unknown.length) throw new Error(`no share card named ${unknown.join(", ")}; known: ${jobs.map((j) => j.id).join(", ")}`);
const out = join(root, "media/share");
mkdirSync(out, { recursive: true });
const browser = await chromium.launch({ executablePath: process.env.CHROME ?? "/Applications/Google Chrome.app/Contents/MacOS/Google Chrome" });

/** Photographs one shot: a fresh tab for each, so every figure starts from its first frame. */
async function photograph(s: Shot): Promise<Photo> {
  const page = await browser.newPage({ viewport: { width: s.vw ?? 1040, height: 1800 }, deviceScaleFactor: 2, reducedMotion: "reduce" });
  try {
    await page.goto(site, { waitUntil: "networkidle" });
    // The header, the phone tab bar and the skip link are fixed to the screen and would sit over the figure; the
    // page's film grain would print over a bare window's transparent surround.
    await page.addStyleTag({ content: "header.top,.tabbar,.skip{display:none!important}body::after{content:none!important}" });
    await page.evaluate(() => document.fonts.ready);
    await page.locator(s.sel).first().scrollIntoViewIfNeeded();
    // Ready once the figure's script has started and every timing badge it shows says NTM's Go has answered.
    const ready = await page
      .waitForFunction(
        ([sel, names]) => {
          const fig = document.querySelector(sel)?.closest<HTMLElement>("[data-fig]");
          if (!fig) return true;
          if ((names as string[]).includes(fig.dataset.fig!) && !fig.hasAttribute("data-ready")) return false;
          return [...fig.querySelectorAll<HTMLElement>("[data-time], [data-live]")].filter((b) => b.getClientRects().length).every((b) => b.dataset.state === "live");
        },
        [s.sel, [...scripted]] as const,
        { timeout: 20000 },
      )
      .then(
        () => true,
        () => false,
      );
    if (!ready) console.warn(`  ${s.sel}: NTM's Go had not answered after 20 s; photographing what the build printed`);
    await page.evaluate(() => document.querySelectorAll(".reveal").forEach((e) => e.classList.add("in")));
    await page.waitForTimeout(900);
    if (s.prep) await s.prep(page);
    // A bare shot keeps only the window itself: the section behind it is painted out along with the page.
    if (s.bare)
      await page.evaluate((sel) => {
        for (let e = document.querySelector(sel)?.parentElement; e; e = e.parentElement) e.style.background = "none";
      }, s.sel);
    // The joint box of the parts kept, brought to the top of the screen so all of it is in view.
    const box = async () =>
      page.evaluate(
        ({ sel, clip, bare }) => {
          const el = document.querySelector(sel)!;
          const parts = clip ? clip.flatMap((c) => [...el.querySelectorAll(c)]) : bare ? [el, ...el.children] : [el];
          const r = parts.map((p) => p.getBoundingClientRect()).filter((b) => b.width && b.height);
          // A window's callouts and shadows need room around it; a figure's parts are cut close, so that nothing
          // beside them shows at the edges, and the panel gives them their margin.
          const pad = bare ? 22 : 1;
          const x = Math.max(0, Math.min(...r.map((b) => b.left)) - pad);
          const y = Math.min(...r.map((b) => b.top)) - pad;
          return { x, y, width: Math.min(innerWidth, Math.max(...r.map((b) => b.right)) + pad) - x, height: Math.max(...r.map((b) => b.bottom)) + pad - y };
        },
        { sel: s.sel, clip: s.clip, bare: s.bare },
      );
    const first = await box();
    await page.evaluate((dy) => window.scrollBy(0, dy), first.y - 24);
    await page.waitForTimeout(300);
    const clip = await box();
    const meta = await page.evaluate((sel) => {
      const fig = document.querySelector(sel)!.closest("[data-fig]");
      const sec = fig?.closest("section");
      return {
        label: sec?.querySelector(".kick")?.textContent?.trim() ?? "",
        tag: fig?.querySelector(".fig-tags .tagged")?.textContent?.trim() ?? "",
      };
    }, s.sel);
    const buf = await page.screenshot({ clip, omitBackground: s.bare });
    return { src: `data:image/png;base64,${buf.toString("base64")}`, ...meta };
  } finally {
    await page.close();
  }
}

// Chrome is closed even when a figure fails to draw, so a failed run leaves no browser behind.
try {
  const cardPage = await browser.newPage({ viewport: { width: 1200, height: 630 }, deviceScaleFactor: 1 });
  for (const j of jobs) {
    if (only.length && !only.includes(j.id)) continue;
    const photos: Photo[] = [];
    for (const s of j.shots) photos.push(await photograph(s));
    for (const wide of [false, true]) {
      await cardPage.setViewportSize({ width: 1200, height: wide ? 600 : 630 });
      await cardPage.setContent(card(j, photos, wide), { waitUntil: "networkidle" });
      await cardPage.evaluate(() => document.fonts.ready);
      // The headline steps down from 68 px until the column holds it with its numbers.
      const fs = await cardPage.evaluate(() => {
        const col = document.querySelector<HTMLElement>(".lcol")!;
        const h1 = col.querySelector<HTMLElement>("h1")!;
        let size = 68;
        h1.style.setProperty("--fs", `${size}px`);
        while (col.scrollHeight > col.clientHeight + 1 && size > 44) h1.style.setProperty("--fs", `${(size -= 2)}px`);
        return size;
      });
      const file = `${j.id}${wide ? "-wide" : ""}.jpg`;
      await cardPage.screenshot({ path: join(out, file), type: "jpeg", quality: 88 });
      console.log(`card ${file}: headline ${fs} px`);
    }
  }
} finally {
  await browser.close();
}
