import { $, $$, embedded, put } from "./lib";
import * as V from "./_modes-view";

export default function mount(root: HTMLElement) {
  const modes = embedded<V.Mode[]>(root, "modes");
  const presets = embedded<V.Preset[]>(root, "presets");
  const byId = new Map(modes.map((m) => [m.id, m]));
  const presetEl = $("[data-preset]", root);
  const modeEl = $("[data-mode]", root);
  let current = presets[0]!;

  // Mounting, and pointing at the mode already described, write nothing: the panels hold that already.
  function describe(id: string) {
    const m = byId.get(id);
    if (!m) return;
    put(modeEl, V.mode(m, current.m.includes(id)));
    for (const b of $$<HTMLButtonElement>(".mode", root)) b.toggleAttribute("data-shown", b.dataset.id === id);
  }
  function pick(i: number) {
    current = presets[i]!;
    for (const b of $$("[data-p]", root)) b.setAttribute("aria-pressed", String(Number(b.dataset.p) === i));
    for (const b of $$<HTMLButtonElement>(".mode", root)) b.dataset.on = String(current.m.includes(b.dataset.id!));
    put(presetEl, V.preset(current, byId));
    describe(current.m[0]!);
  }

  root.addEventListener("click", (e) => {
    const t = e.target as Element;
    const p = t.closest<HTMLButtonElement>("[data-p]");
    if (p) return pick(Number(p.dataset.p));
    const m = t.closest<HTMLButtonElement>(".mode, [data-mode-id]");
    if (m) describe(m.dataset.id ?? m.dataset.modeId!);
  });
  root.addEventListener("pointerover", (e) => {
    const m = (e.target as Element).closest<HTMLButtonElement>(".mode, [data-mode-id]");
    if (m) describe(m.dataset.id ?? m.dataset.modeId!);
  });
  root.addEventListener("focusin", (e) => {
    const m = (e.target as Element).closest<HTMLButtonElement>(".mode, [data-mode-id]");
    if (m) describe(m.dataset.id ?? m.dataset.modeId!);
  });
  // Eighty squares are one stop in the tab order; the arrow keys move between them.
  const squares = $$<HTMLButtonElement>(".mode", root);
  $("[data-grid]", root).addEventListener("keydown", (e) => {
    const step = { ArrowRight: 1, ArrowDown: 1, ArrowLeft: -1, ArrowUp: -1, Home: -1e9, End: 1e9 }[e.key];
    if (step === undefined) return;
    const i = squares.indexOf(document.activeElement as HTMLButtonElement);
    if (i < 0) return;
    e.preventDefault();
    const next = squares[Math.max(0, Math.min(squares.length - 1, i + step))]!;
    for (const s of squares) s.tabIndex = -1;
    next.tabIndex = 0;
    next.focus();
  });
  pick(0);
}
