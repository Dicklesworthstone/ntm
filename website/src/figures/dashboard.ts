import { $, $$, calm } from "./lib";

/** The dashboard screenshot's numbered parts: picking one in the key scrolls the screenshot to it and rings its number. */
export default function mount(root: HTMLElement) {
  // div.shot: the figure's "Screenshot" tag is a span.tagged.shot.
  const shot = $("div.shot", root);
  const spots = $$<HTMLElement>("[data-spot]", root);
  let timer = 0;
  root.addEventListener("click", (e) => {
    const b = (e.target as Element).closest<HTMLButtonElement>("[data-goto]");
    if (!b) return;
    const spot = spots[Number(b.dataset.goto)];
    if (!spot) return;
    // One layout read, on a click: where the number sits inside the scrolled screenshot.
    const left = spot.offsetLeft - shot.clientWidth / 2;
    shot.scrollTo({ left: Math.max(0, left), behavior: calm ? "auto" : "smooth" });
    for (const s of spots) s.classList.toggle("lit", s === spot);
    clearTimeout(timer);
    timer = window.setTimeout(() => spot.classList.remove("lit"), 2400);
  });
}
