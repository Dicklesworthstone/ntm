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
const doing = (n) => panes.map((_, i) => STATES[(n + i * 3) % STATES.length]);
function beat(n) {
  if (n === last) return;
  last = n;
  if (layers.length) show(layer(doing(n)));
}

// A change of colour is a crossfade the compositor runs (site.css .marks): fading the panes' fill instead would
// repaint the whole page on every frame of it. The mark as served and a copy of it for each set of pane states
// are stacked; their weights move the way CSS moves one transitioning value: from wherever the fade is to the
// new copy, with the mark's ease and duration, and a fade sent straight back to where it started takes only as
// long as it has run. Those are the colours the panes' own fill transitions showed, except that one pane alone
// could be sent back (a second quick step) and so arrive a little sooner.
const EASE = "cubic-bezier(0.19, 1, 0.22, 1)"; // --ease
const FADE = 450;
const layers = [];
let stack = null;
let shown = 0;
let fade = null;
const same = (a, b) => b.every((x, i) => (a[i] ?? 0) === x);
// The copy of the mark whose panes are doing these things, made the first time it is needed.
function layer(states) {
  const key = states.join();
  let i = layers.findIndex((l) => l.key === key);
  if (i < 0) {
    const copy = layers[0].el.cloneNode(true);
    $$(".pane", copy).forEach((p, j) => {
      p.dataset.state = states[j];
    });
    stack.append(copy);
    i = layers.push({ key, el: copy }) - 1;
  }
  return i;
}
// Each copy's weight now. The fade's animations share their timing, so one eased progress serves them all.
function weights() {
  const a = fade?.anims[0];
  const p = a && a.playState !== "finished" ? (a.effect.getComputedTiming().progress ?? 0) : 1;
  return layers.map((_, i) => {
    const end = i === shown ? 1 : 0;
    return p === 1 ? end : (fade.from[i] ?? 0) + (end - (fade.from[i] ?? 0)) * p;
  });
}
function show(i) {
  if (i === shown) return;
  const now = weights();
  const to = layers.map((_, j) => (j === i ? 1 : 0));
  const a = fade?.anims[0];
  let factor = 1;
  let back = now;
  if (a && a.playState !== "finished" && same(fade.back, to)) {
    factor = Math.min(1, Math.abs((a.effect.getComputedTiming().progress ?? 0) * fade.factor + 1 - fade.factor));
    back = layers.map((_, j) => (j === shown ? 1 : 0));
  }
  fade?.anims.forEach((x) => x.cancel());
  shown = i;
  const f = same(now, to) ? null : { from: now, back, factor, anims: [] };
  fade = f;
  stack.classList.toggle("fading", !!f);
  layers.forEach((l, j) => {
    if (l.el.style.opacity !== String(to[j])) l.el.style.opacity = to[j];
    if (f && now[j] !== to[j]) f.anims.push(l.el.animate({ opacity: [now[j], to[j]] }, { duration: FADE * factor, easing: EASE }));
  });
  // Painted again once the fade is over (a fade a new step cuts short is cancelled, which does not finish it).
  if (f) f.anims[0].onfinish = () => fade === f && stack.classList.remove("fading");
}
if (!calm && panes.length) {
  const mark = panes[0].ownerSVGElement;
  stack = document.createElement("span");
  stack.className = "marks";
  mark.replaceWith(stack);
  stack.append(mark);
  layers.push({ key: "", el: mark });
  // The four sets the steps go through, made now rather than while the page scrolls.
  for (let n = 0; n < STATES.length; n++) layer(doing(n));
}
// An empty strip of the page, placed in page coordinates for an observer to watch.
function strip(top, height) {
  const el = document.createElement("span");
  el.setAttribute("aria-hidden", "true");
  el.style.cssText = `position:absolute;left:0;top:${top}px;width:1px;height:${height}px;pointer-events:none`;
  document.body.append(el);
  return el;
}

// Where the page opens (it may open scrolled), read once, in the first frame: an observer's first report comes then,
// after the frame's layout and before its paint. Reading the scroll position any earlier would lay out the whole
// page inside this script. The step marks are placed from what it finds.
let place = () => {};
const opening = new ResizeObserver(() => {
  opening.disconnect();
  const opened = scrollY;
  document.body.classList.toggle("scrolled", opened > 24);
  if (!calm) beat(Math.floor(opened / STEP));
  place();
});
opening.observe(document.documentElement);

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
  place = () =>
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
