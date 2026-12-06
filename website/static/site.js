const $ = (selector, root = document) => root.querySelector(selector);
const $$ = (selector, root = document) => [...root.querySelectorAll(selector)];
const calm = matchMedia("(prefers-reduced-motion: reduce)").matches;

/* ---------- Header ---------- */
// Where the browser has scroll-driven animations, nothing here runs on every scroll frame: site.css ties
// the progress bar to the scroll, and observers report when the page passes 24px or a 220px step from
// geometry the browser has already worked out, so no script reads the scroll position or forces a layout.
const bar = $(".progress i");
// The mark is a tmux window: as the page scrolls, its three panes take turns working and idling.
const panes = $$(".top .mark .pane");
const STATES = ["working", "idle", "working", "waiting"];
const STEP = 220;
let last = -1;
function beat(n) {
  if (n === last) return;
  last = n;
  panes.forEach((p, i) => {
    p.dataset.state = STATES[(n + i * 3) % STATES.length];
  });
}
// An empty strip of the page, placed in page coordinates for an observer to watch.
function strip(top, height) {
  const el = document.createElement("span");
  el.setAttribute("aria-hidden", "true");
  el.style.cssText = `position:absolute;left:0;top:${top}px;width:1px;height:${height}px;pointer-events:none`;
  document.body.append(el);
  return el;
}

// Where the page opens (it may open scrolled), read once.
const opened = scrollY;
document.body.classList.toggle("scrolled", opened > 24);
if (!calm) beat(Math.floor(opened / STEP));

// Scrolled means past 24px: the page's top 24px have left the viewport. An edge that only touches the
// viewport still intersects, so at exactly 24px the header is not yet solid, as before.
new IntersectionObserver((entries) => document.body.classList.toggle("scrolled", !entries.at(-1).isIntersecting)).observe(strip(0, 24));

// The mark moves on every 220px. Two zero-height marks sit where the current step and the next begin, and
// the root ends at the viewport's top edge: the page is in the step while it has reached the first mark
// and not the second (touching counts), which is floor(scrollY / 220) with no gap between steps. When that
// stops holding, the entry's rect gives the scroll offset, and the marks move to the new step by transform
// (no layout) and are observed afresh so their first reports arrive. Zero height adds no scroll room.
if (!calm && panes.length) {
  const marks = [strip(0, 0), strip(0, 0)];
  const seen = new Map();
  const place = () =>
    marks.forEach((m, i) => {
      m.style.transform = `translateY(${(last + i) * STEP}px)`;
      steps.unobserve(m);
      steps.observe(m);
    });
  const steps = new IntersectionObserver(
    (entries) => {
      for (const e of entries) seen.set(e.target, e.isIntersecting);
      if (seen.size < 2 || (seen.get(marks[0]) && !seen.get(marks[1]))) return;
      const e = entries.at(-1);
      const y = (last + marks.indexOf(e.target)) * STEP - e.boundingClientRect.top;
      let n = Math.floor(y / STEP);
      // The observer says the page left the step; float rounding of y at a boundary must not say otherwise.
      if (n === last) n += y >= (last + 0.5) * STEP ? 1 : -1;
      beat(n);
      seen.clear();
      place();
    },
    { rootMargin: `${2 * STEP}px 0px -100% 0px` },
  );
  place();
}

// The progress bar: site.css drives it from the scroll where the browser supports that; elsewhere it is set
// each frame. The condition matches site.css exactly.
if (bar && !CSS.supports("(animation-timeline: scroll(root)) and (animation-duration: auto)")) {
  let queued = 0;
  const fill = () => {
    queued = 0;
    const room = document.documentElement.scrollHeight - innerHeight;
    bar.style.transform = `scaleX(${room > 0 ? Math.min(1, scrollY / room) : 0})`;
  };
  addEventListener("scroll", () => (queued ||= requestAnimationFrame(fill)), { passive: true });
  fill();
}

// A defined word's definition opens above it (home.css). As a reader points at one or moves to it, the
// definition is placed so that all of it is on the screen. This reads where that one word is, when the
// reader reaches it; never while the page scrolls.
function fit(event) {
  const word = event.target.closest?.(".term");
  if (!word) return;
  const def = $(".def", word);
  const at = word.getBoundingClientRect().left;
  const room = document.documentElement.clientWidth;
  const wide = Math.min(19 * 16, room - 32);
  const left = Math.max(12, Math.min(at, room - 12 - wide));
  def.style.left = `${Math.round(left - at)}px`;
}
addEventListener("pointerover", fit, { passive: true });
addEventListener("focusin", fit);

const menu = $(".menu");
if (menu) {
  addEventListener("click", (event) => {
    if (menu.open && (!menu.contains(event.target) || event.target.closest("a"))) menu.open = false;
  });
  addEventListener("keydown", (event) => {
    if (event.key !== "Escape" || !menu.open) return;
    menu.open = false;
    $("summary", menu).focus();
  });
}
