/** The page's behaviour: entrances, the chapter marker, copy buttons, and figures that load as they come near. */

import { figures } from "virtual:figures";
import { copyText } from "../figures/lib";
import { palette } from "./palette";

// A chapter's own page (/watch/ and so on) is the whole site, opened at that chapter.
// Figures above it mount and grow while it loads, so the chapter is held in place until the reader
// scrolls, clicks or types, or for a few seconds.
const opening = document.body.dataset.start;
if (opening && !location.hash) {
  const target = document.getElementById(opening);
  if (target) {
    if ("scrollRestoration" in history) history.scrollRestoration = "manual";
    let held = true;
    const pin = () => held && target.scrollIntoView({ block: "start" });
    const grown = new ResizeObserver(pin);
    const release = () => {
      held = false;
      grown.disconnect();
    };
    for (const kind of ["wheel", "touchstart", "keydown", "pointerdown"]) addEventListener(kind, release, { once: true, passive: true });
    setTimeout(release, 6000);
    requestAnimationFrame(pin);
    grown.observe(document.querySelector("main") ?? document.body);
  }
}

async function mount(el: HTMLElement) {
  const load = (figures as Record<string, () => Promise<{ default: (el: HTMLElement) => void }>>)[el.dataset.fig!];
  if (!load) return;
  try {
    (await load()).default(el);
    el.dataset.ready = "";
  } catch (error) {
    console.error(`Figure ${el.dataset.fig} did not start`, error);
    const note = document.createElement("p");
    note.className = "noscript";
    note.textContent = "This figure needs a reload. Refresh the page to bring it back.";
    (el.querySelector(".fig-body") ?? el).append(note);
  }
}

const near = new IntersectionObserver(
  (entries) => {
    for (const e of entries) {
      if (!e.isIntersecting) continue;
      near.unobserve(e.target);
      void mount(e.target as HTMLElement);
    }
  },
  { rootMargin: "900px 0px" },
);
for (const el of document.querySelectorAll<HTMLElement>("[data-fig]")) near.observe(el);

const shown = new IntersectionObserver(
  (entries) => {
    for (const e of entries) {
      if (!e.isIntersecting) continue;
      shown.unobserve(e.target);
      e.target.classList.add("seen");
    }
  },
  { rootMargin: "0px 0px -6% 0px", threshold: 0.02 },
);
for (const el of document.querySelectorAll(".reveal, .fig")) shown.observe(el);

// Copy buttons anywhere on the page.
addEventListener("click", (e) => {
  const b = (e.target as Element).closest<HTMLElement>("[data-copy]");
  if (b) void copyText(b, b.dataset.copy!);
});

// Marks the chapter being read in the header: the one whose box spans the line 42% down the viewport,
// its top at or above the line and its bottom below it.
const spies = [...document.querySelectorAll<HTMLElement>("[data-spy]")];
const chapters = [...document.querySelectorAll<HTMLElement>("[data-chapter]")];
let line = 0;
let current = "";
const spans = (box: DOMRectReadOnly) => box.top <= line && box.bottom > line;
const mark = (hit: HTMLElement | undefined) => {
  const id = hit?.dataset.chapter ?? "";
  if (id === current) return;
  current = id;
  for (const a of spies) {
    if (a.dataset.spy === id) a.setAttribute("aria-current", "true");
    else a.removeAttribute("aria-current");
  }
};

// Nothing reads the layout while the page scrolls. Root margins are whole pixels, so two observers watch the
// whole-pixel lines either side of the line, each root running from its line down past the page's end: a
// chapter starts to intersect when its bottom reaches a line and is wholly inside once its top has, and each
// time that changes the observer reports the chapter's box. The scroll moves in whole pixels too, so an edge
// between the two lines can't have moved since its report, and anywhere else the test can't change answer
// before the next report: testing the last box reported is the same as testing the box now.
const reports = new Map<Element, IntersectionObserverEntry>();
let lines: IntersectionObserver[] = [];
// Takes what both observers have queued, so one decision sees both lines' reports from a frame.
const take = (entries: IntersectionObserverEntry[] = []) => {
  for (const o of lines) entries = entries.concat(o.takeRecords());
  if (!entries.length) return;
  for (const e of entries) {
    const seen = reports.get(e.target);
    if (!seen || seen.time <= e.time) reports.set(e.target, e);
  }
  mark(
    chapters.find((c) => {
      const r = reports.get(c);
      return r !== undefined && spans(r.boundingClientRect);
    }),
  );
};
const watch = () => {
  for (const o of lines) {
    o.takeRecords();
    o.disconnect();
  }
  line = innerHeight * 0.42;
  lines = [0, 1].map(
    (k) => new IntersectionObserver(take, { rootMargin: `${-(Math.floor(line) + k)}px 1000000px 1000000px`, threshold: [0, 1] }),
  );
  for (const o of lines) for (const c of chapters) o.observe(c);
};
// First called as the page opens, below: innerHeight, on a phone, also lays out the page.
addEventListener("resize", watch);
// The observers report after the frame that moved the page, in a task a busy page can hold past the next
// frame. While the page scrolls, and for a frame after, each frame takes their reports itself, so the
// mark is never more than a frame behind the scroll.
let looking = 0;
const look = () => {
  take();
  if (--looking > 0) requestAnimationFrame(look);
};
addEventListener(
  "scroll",
  () => {
    if (looking <= 0) requestAnimationFrame(look);
    looking = 2;
  },
  { passive: true },
);
// A box above a chapter that grows or shrinks moves it, perhaps by part of a pixel and so past the line
// without crossing either whole-pixel one; observing the chapters afresh brings new reports.
// As the page opens (perhaps scrolled to a chapter), the line is placed and the mark read once, so it is there
// from the first frame. On a fresh load both wait for this observer's first report, which comes in that frame
// after its layout and before its paint: any earlier, they would lay out the whole page inside this script.
// The line observers still report first at the end of that frame.
let opened = false;
const open = () => {
  opened = true;
  watch();
  mark(chapters.find((c) => spans(c.getBoundingClientRect())));
};
const moved = new ResizeObserver(() => {
  if (!opened) open();
  for (const o of lines)
    for (const c of chapters) {
      o.unobserve(c);
      o.observe(c);
    }
});
const main = document.querySelector("main");
for (const el of main ? [main, ...main.children] : []) moved.observe(el, { box: "border-box" });
// A reload or a return through history restores the scroll position while the page loads, and only a layout made
// after the page is parsed and before it has loaded puts it back exactly (later, it stays some pixels off). There
// the read stays in this script, where it is that layout.
const nav = performance.getEntriesByType?.("navigation")[0] as PerformanceNavigationTiming | undefined;
if (nav?.type === "reload" || nav?.type === "back_forward") open();

palette();
