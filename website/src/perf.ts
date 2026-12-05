/**
 * Performance harness: what the page costs to load, to scroll and to sit on, measured in Chrome.
 *
 *   PORT=4377 bun src/perf.ts [load|scroll|idle ...] [--device desktop|phone] [--runs N] [--throttle X] [--out file.json]
 *
 * Needs a preview of a fresh build running (`bun run serve`; PORT defaults to 4321). The CPU throttle
 * slows the page's main thread the way a slower machine would; compositor, raster and GPU work are not
 * slowed, so dropped frames there are real on this machine too.
 *
 * Scenarios
 *   load    fresh cache: first and largest paint, layout shift, long tasks and total blocking time
 *   scroll  top to bottom with a real scroll gesture: dropped frames, rAF gaps, long animation frames
 *           with the scripts in them, layout shift, and where main-thread time goes
 *   idle    sitting still at the hero and further down: main-thread busy share, and what keeps it busy
 *
 * Attribution by ablation (measurement only): --css "<rules>" adds a style sheet to every page, so a
 * suspected cost can be switched off and the difference measured before any code is changed.
 * TRACE_DIR=<dir> keeps each raw Chrome trace for reading in the Performance panel.
 */
import { writeFileSync } from "node:fs";
import { chromium, type Browser, type CDPSession, type Page } from "playwright-core";

const argv = process.argv.slice(2);
const flag = (name: string, fallback: string) => {
  const i = argv.indexOf(`--${name}`);
  return i >= 0 ? argv[i + 1]! : fallback;
};
const scenarios = argv.filter((a, i) => !a.startsWith("--") && !argv[i - 1]?.startsWith("--"));
const device = flag("device", "desktop") as "desktop" | "phone";
const runs = Number(flag("runs", "5"));
const throttle = Number(flag("throttle", device === "phone" ? "6" : "4"));
const out = flag("out", "");
const ablate = flag("css", "");
const site = `http://localhost:${Number(process.env.PORT ?? 4321)}/`;

const DEVICES = {
  desktop: { viewport: { width: 1440, height: 900 }, deviceScaleFactor: 2, isMobile: false, hasTouch: false },
  phone: { viewport: { width: 390, height: 844 }, deviceScaleFactor: 3, isMobile: true, hasTouch: true },
} as const;

/** Collected inside the page from the first byte: paints, shifts, long tasks and long animation frames. */
const PROBE = `(() => {
  const p = (window.__perf = { fcp: 0, lcp: 0, shifts: [], lt: [], loaf: [], raf: [], rafOn: false });
  const describe = (n) => {
    if (!n || n.nodeType !== 1) return n ? n.nodeName : "?";
    const id = n.id ? "#" + n.id : "";
    const cls = n.classList && n.classList.length ? "." + [...n.classList].slice(0, 2).join(".") : "";
    const fig = n.closest && n.closest("[data-fig]");
    return n.tagName.toLowerCase() + id + cls + (fig ? " in " + fig.dataset.fig : "");
  };
  const watch = (type, fn) => { try { new PerformanceObserver((l) => l.getEntries().forEach(fn)).observe({ type, buffered: true }); } catch {} };
  watch("paint", (e) => { if (e.name === "first-contentful-paint") p.fcp = e.startTime; });
  watch("largest-contentful-paint", (e) => { p.lcp = e.startTime; });
  watch("layout-shift", (e) => { if (!e.hadRecentInput) p.shifts.push({ t: e.startTime, v: e.value, src: (e.sources || []).map((s) => describe(s.node) + " " + Math.round(s.previousRect.y) + "→" + Math.round(s.currentRect.y)) }); });
  watch("longtask", (e) => { p.lt.push({ t: e.startTime, d: e.duration }); });
  watch("long-animation-frame", (e) => { p.loaf.push({ t: e.startTime, d: e.duration, block: e.blockingDuration, style: e.renderStart ? e.startTime + e.duration - e.styleAndLayoutStart : 0, scripts: e.scripts.map((s) => ({ src: (s.sourceURL || "").replace(location.origin, "") + ":" + (s.sourceFunctionName || "") + " " + s.invoker, d: s.duration, forced: s.forcedStyleAndLayoutDuration })) }); });
  // Frame gaps are recorded only between start() and stop(): a loop left running would itself keep
  // the main thread drawing every frame and spoil the idle measurement.
  let last = 0;
  const tick = (t) => { if (!p.rafOn) { last = 0; return; } if (last) p.raf.push(t - last); last = t; requestAnimationFrame(tick); };
  p.start = () => { p.rafOn = true; requestAnimationFrame(tick); };
  p.stop = () => { p.rafOn = false; };
})();`;

interface Probe {
  fcp: number;
  lcp: number;
  shifts: { t: number; v: number; src: string[] }[];
  lt: { t: number; d: number }[];
  loaf: { t: number; d: number; block: number; style: number; scripts: { src: string; d: number; forced: number }[] }[];
  raf: number[];
}

const q = (xs: number[], p: number) => {
  if (!xs.length) return 0;
  const s = [...xs].sort((a, b) => a - b);
  return s[Math.min(s.length - 1, Math.floor((p / 100) * s.length))]!;
};
const r1 = (n: number) => Math.round(n * 10) / 10;
const sum = (xs: number[]) => xs.reduce((a, b) => a + b, 0);
const most = (xs: number[]) => xs.reduce((a, b) => Math.max(a, b), 0);

async function open(browser: Browser, warm = false) {
  const ctx = await browser.newContext({ ...DEVICES[device], reducedMotion: "no-preference" });
  await ctx.addInitScript(PROBE);
  if (ablate)
    await ctx.addInitScript(`addEventListener("DOMContentLoaded", () => { const s = document.createElement("style"); s.textContent = ${JSON.stringify(ablate)}; document.head.append(s); });`);
  const page = await ctx.newPage();
  const cdp = await ctx.newCDPSession(page);
  await cdp.send("Emulation.setCPUThrottlingRate", { rate: throttle });
  if (!warm) await cdp.send("Network.setCacheDisabled", { cacheDisabled: true });
  return { ctx, page, cdp };
}

const probe = (page: Page) => page.evaluate(() => (window as unknown as { __perf: Probe }).__perf);

/* ---------- Trace: where main-thread, raster and GPU time goes, and which frames were dropped ---------- */
const CATEGORIES = [
  "devtools.timeline",
  "disabled-by-default-devtools.timeline",
  "disabled-by-default-devtools.timeline.frame",
  "toplevel",
  "blink",
  "cc",
  "gpu",
  "viz",
  "benchmark",
  "graphics.pipeline",
  "v8",
  "loading",
  "blink.animations",
];
interface TraceEvent {
  name: string;
  cat: string;
  ph: string;
  pid: number;
  tid: number;
  ts: number;
  dur?: number;
  args?: Record<string, any>;
  id2?: { local?: string; global?: string };
  id?: string;
}
async function traced<T>(browser: Browser, page: Page, body: () => Promise<T>) {
  await browser.startTracing(page, { categories: CATEGORIES });
  const value = await body();
  const buf = await browser.stopTracing();
  if (process.env.TRACE_DIR) writeFileSync(`${process.env.TRACE_DIR}/trace-${Date.now()}.json`, buf);
  const events: TraceEvent[] = JSON.parse(buf.toString()).traceEvents;
  return { value, summary: summarize(events) };
}

/** Main-thread time by kind of work, raster and GPU busy time, and compositor frames presented or dropped. */
function summarize(events: TraceEvent[]) {
  const names = new Map<string, string>();
  for (const e of events) if (e.ph === "M" && e.name === "thread_name") names.set(`${e.pid}:${e.tid}`, e.args!.name);
  // The page's renderer: the process whose main thread ran its scripts.
  const counts = new Map<number, number>();
  for (const e of events) if (e.name === "FunctionCall" || e.name === "EvaluateScript") counts.set(e.pid, (counts.get(e.pid) ?? 0) + 1);
  const pid = [...counts].sort((a, b) => b[1] - a[1])[0]?.[0];
  const thread = (e: TraceEvent) => names.get(`${e.pid}:${e.tid}`) ?? "";
  const main = events.filter((e) => e.pid === pid && thread(e) === "CrRendererMain" && e.ph === "X" && e.dur);
  // Tasks nest (a scheduler task wraps the task it runs), so busy time is the union of their intervals.
  const tasks = main.filter((e) => e.name === "RunTask" || e.name === "ThreadControllerImpl::RunTask");
  const union = (xs: TraceEvent[]) => {
    let total = 0;
    let end = -Infinity;
    for (const e of [...xs].sort((a, b) => a.ts - b.ts)) {
      const s = Math.max(e.ts, end);
      const f = e.ts + e.dur!;
      if (f > s) total += f - s;
      end = Math.max(end, f);
    }
    return total / 1000;
  };
  let t0 = Infinity;
  let t1 = 0;
  for (const e of events) {
    if (e.ts <= 0 || e.ph === "M") continue;
    t0 = Math.min(t0, e.ts);
    t1 = Math.max(t1, e.ts + (e.dur ?? 0));
  }
  const wall = (t1 - t0) / 1000;
  const KINDS: Record<string, string> = {
    UpdateLayoutTree: "style",
    "Document::updateStyle": "style",
    Layout: "layout",
    PrePaint: "prepaint",
    Paint: "paint",
    Layerize: "layerize",
    "PaintArtifactCompositor::Update": "layerize",
    Commit: "commit",
    UpdateLayer: "paint",
    HitTest: "hittest",
    ParseHTML: "parse",
    EvaluateScript: "script",
    FunctionCall: "script",
    "v8.compile": "compile",
    "v8.compileModule": "compile",
    "V8.GC_SCAVENGER": "gc",
    MinorGC: "gc",
    MajorGC: "gc",
    "V8.GCScavenger": "gc",
    "V8.GCFinalizeMC": "gc",
    "IntersectionObserverController::computeIntersections": "intersection",
    "ScrollableArea::UpdateAfterLayout": "layout",
  };
  // Self time per kind: an event's duration minus that of the classified events nested in it.
  const byKind: Record<string, number> = {};
  const classified = main.filter((e) => KINDS[e.name]).sort((a, b) => a.ts - b.ts || b.dur! - a.dur!);
  const stack: TraceEvent[] = [];
  const self = new Map<TraceEvent, number>();
  for (const e of classified) {
    while (stack.length && stack.at(-1)!.ts + stack.at(-1)!.dur! <= e.ts) stack.pop();
    const parent = stack.at(-1);
    if (parent) self.set(parent, (self.get(parent) ?? parent.dur!) - e.dur!);
    self.set(e, self.get(e) ?? e.dur!);
    stack.push(e);
  }
  for (const [e, t] of self) byKind[KINDS[e.name]!] = (byKind[KINDS[e.name]!] ?? 0) + Math.max(0, t) / 1000;
  const busy = union(tasks);
  const other = Math.max(0, busy - sum(Object.values(byKind)));
  const threadBusy = (match: (n: string) => boolean) =>
    union(events.filter((e) => e.ph === "X" && e.dur && match(thread(e)) && (e.name === "RunTask" || e.name === "ThreadControllerImpl::RunTask")));
  // Frames: one PipelineReporter per frame the compositor meant to produce, with whether it was
  // presented or dropped and whether it showed unrastered (checkerboarded) content.
  const frames: Record<string, number> = {};
  let checker = 0;
  let mainAnim = 0;
  for (const e of events) {
    if (e.name !== "PipelineReporter" || (e.ph !== "b" && e.ph !== "X")) continue;
    const f = e.args?.frame_reporter ?? e.args?.chrome_frame_reporter ?? {};
    const state = f.state ?? "?";
    frames[state] = (frames[state] ?? 0) + 1;
    if (f.has_missing_content || f.checkerboarded_needs_raster || f.checkerboarded_needs_record) checker++;
    if (f.has_main_animation) mainAnim++;
  }
  const presented = (frames.STATE_PRESENTED_ALL ?? 0) + (frames.STATE_PRESENTED_PARTIAL ?? 0);
  const dropped = frames.STATE_DROPPED ?? 0;
  const longest = tasks.map((e) => e.dur! / 1000).sort((a, b) => b - a).slice(0, 5).map(r1);
  // Animations Blink could not hand to the compositor, and why: these tick on the main thread every frame.
  const failed = new Map<string, number>();
  for (const e of events) {
    const d = e.args?.data;
    if (e.name !== "Animation" || !d || (!d.compositeFailed && !d.unsupportedProperties?.length)) continue;
    const key = `${d.displayName ?? d.name ?? "?"} failed=${d.compositeFailed}${d.unsupportedProperties?.length ? ` unsupported=${d.unsupportedProperties.join(",")}` : ""}`;
    failed.set(key, (failed.get(key) ?? 0) + 1);
  }
  return {
    wall: r1(wall),
    mainBusy: r1(busy),
    mainBusyPct: r1((busy / wall) * 100),
    byKind: Object.fromEntries(Object.entries({ ...byKind, other }).map(([k, v]) => [k, r1(v)]).sort((a, b) => (b[1] as number) - (a[1] as number))),
    longestTasks: longest,
    compositor: r1(threadBusy((n) => n === "Compositor")),
    gpu: r1(threadBusy((n) => n === "CrGpuMain" || n === "VizCompositorThread" || n.startsWith("CompositorTileWorker"))),
    frames: {
      presented,
      dropped,
      partial: frames.STATE_PRESENTED_PARTIAL ?? 0,
      idle: frames.STATE_NO_UPDATE_DESIRED ?? 0,
      droppedPct: r1((dropped / Math.max(1, presented + dropped)) * 100),
      checkerboarded: checker,
      withMainThreadAnimation: mainAnim,
    },
    notComposited: [...failed].sort((a, b) => b[1] - a[1]).map(([k, n]) => `${n}x ${k}`).slice(0, 10),
  };
}

/* ---------- Scenarios ---------- */
async function load(browser: Browser) {
  const { ctx, page } = await open(browser);
  const t = Date.now();
  await page.goto(site, { waitUntil: "load" });
  const loaded = Date.now() - t;
  await page.waitForTimeout(4000);
  const p = await probe(page);
  await ctx.close();
  const blocking = sum(p.lt.filter((e) => e.t >= p.fcp).map((e) => Math.max(0, e.d - 50)));
  return {
    fcp: r1(p.fcp),
    lcp: r1(p.lcp),
    loadMs: loaded,
    cls: Math.round(sum(p.shifts.map((s) => s.v)) * 1000) / 1000,
    tbt: r1(blocking),
    longTasks: p.lt.length,
    longest: r1(most(p.lt.map((e) => e.d))),
    shifts: p.shifts.filter((s) => s.v > 0.001).map((s) => `${r1(s.t)}ms ${s.v.toFixed(4)} ${s.src.join(", ")}`),
  };
}

async function scroll(browser: Browser) {
  const { ctx, page, cdp } = await open(browser, true);
  await page.goto(site, { waitUntil: "load" });
  await page.waitForTimeout(2500);
  const before = await probe(page);
  const { height, inner } = await page.evaluate(() => ({ height: document.documentElement.scrollHeight, inner: innerHeight }));
  await page.evaluate(() => (window as unknown as { __perf: { start(): void } }).__perf.start());
  const { summary } = await traced(browser, page, async () => {
    await (cdp as CDPSession).send("Input.synthesizeScrollGesture", {
      x: Math.round(DEVICES[device].viewport.width / 2),
      y: Math.round(inner / 2),
      yDistance: -(height - inner),
      speed: device === "phone" ? 2400 : 2000,
      gestureSourceType: device === "phone" ? "touch" : "mouse",
      repeatCount: 0,
    });
    await page.waitForTimeout(800);
  });
  await page.evaluate(() => (window as unknown as { __perf: { stop(): void } }).__perf.stop());
  const p = await probe(page);
  await ctx.close();
  const loaf = p.loaf.slice(before.loaf.length);
  const shifts = p.shifts.slice(before.shifts.length);
  const scripts = new Map<string, { d: number; forced: number; n: number }>();
  for (const f of loaf)
    for (const s of f.scripts) {
      const k = scripts.get(s.src) ?? { d: 0, forced: 0, n: 0 };
      k.d += s.d;
      k.forced += s.forced;
      k.n++;
      scripts.set(s.src, k);
    }
  return {
    pageHeight: height,
    raf: { frames: p.raf.length, p50: r1(q(p.raf, 50)), p95: r1(q(p.raf, 95)), p99: r1(q(p.raf, 99)), max: r1(most(p.raf)), over20: p.raf.filter((d) => d > 20).length, over34: p.raf.filter((d) => d > 34).length },
    loaf: { count: loaf.length, blocking: r1(sum(loaf.map((f) => f.block))), longest: r1(most(loaf.map((f) => f.d))) },
    topScripts: [...scripts].sort((a, b) => b[1].d - a[1].d).slice(0, 8).map(([k, v]) => `${r1(v.d)}ms (forced layout ${r1(v.forced)}ms, ${v.n}x) ${k}`),
    cls: Math.round(sum(shifts.map((s) => s.v)) * 1000) / 1000,
    shifts: shifts.filter((s) => s.v > 0.0005).map((s) => `${s.v.toFixed(4)} ${s.src.join(", ")}`).slice(0, 12),
    trace: summary,
  };
}

async function idle(browser: Browser) {
  const out: Record<string, unknown> = {};
  for (const [where, y] of [["hero", 0], ["mid", 0.45]] as const) {
    const { ctx, page } = await open(browser, true);
    await page.goto(site, { waitUntil: "load" });
    if (y) {
      await page.evaluate((y) => window.scrollTo({ top: document.documentElement.scrollHeight * y, behavior: "instant" }), y);
    }
    await page.waitForTimeout(3000);
    const { summary } = await traced(browser, page, () => page.waitForTimeout(6000));
    out[where] = summary;
    await ctx.close();
  }
  return out;
}

/* ---------- Runs and the summary across them ---------- */
const SCENARIOS = { load, scroll, idle } as const;
const browser = await chromium.launch({
  executablePath: process.env.CHROME ?? "/Applications/Google Chrome.app/Contents/MacOS/Google Chrome",
  args: ["--enable-gpu-rasterization"],
});
const report: Record<string, unknown> = { site, device, throttle, runs, at: new Date().toISOString() };
try {
  for (const name of scenarios.length ? scenarios : ["load", "scroll", "idle"]) {
    const fn = SCENARIOS[name as keyof typeof SCENARIOS];
    if (!fn) throw new Error(`unknown scenario ${name}; known: ${Object.keys(SCENARIOS).join(", ")}`);
    const results = [];
    for (let i = 0; i < (name === "idle" ? Math.min(runs, 3) : runs); i++) results.push(await fn(browser));
    report[name] = results;
    console.log(`${name}: ${results.length} runs`);
  }
} finally {
  await browser.close();
}
if (out) writeFileSync(out, JSON.stringify(report, null, 1));
else console.log(JSON.stringify(report, null, 1));
