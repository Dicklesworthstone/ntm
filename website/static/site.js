const $ = (selector, root = document) => root.querySelector(selector);
const $$ = (selector, root = document) => [...root.querySelectorAll(selector)];
const calm = matchMedia("(prefers-reduced-motion: reduce)").matches;

/* ---------- Header ---------- */
const bar = $(".progress i");
// The mark is a tmux window: as the page scrolls, its three panes take turns working and idling.
const panes = $$(".top .mark .pane");
const STATES = ["working", "idle", "working", "waiting"];
let queued = 0;
let last = -1;
function scrolled() {
  queued = 0;
  document.body.classList.toggle("scrolled", scrollY > 24);
  const room = document.documentElement.scrollHeight - innerHeight;
  if (bar) bar.style.transform = `scaleX(${room > 0 ? Math.min(1, scrollY / room) : 0})`;
  if (calm) return;
  const beat = Math.floor(scrollY / 220);
  if (beat === last) return;
  last = beat;
  panes.forEach((p, i) => {
    p.dataset.state = STATES[(beat + i * 3) % STATES.length];
  });
}
addEventListener("scroll", () => (queued ||= requestAnimationFrame(scrolled)), { passive: true });
scrolled();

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
