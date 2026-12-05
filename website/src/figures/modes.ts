import { $, $$, embedded, esc } from "./lib";

interface Mode {
  id: string;
  code: string;
  name: string;
  cat: string;
  l: string;
  tier: string;
  s: string;
}
interface Preset {
  n: string;
  d: string;
  desc: string;
  m: string[];
  s: string;
}

export default function mount(root: HTMLElement) {
  const modes = embedded<Mode[]>(root, "modes");
  const presets = embedded<Preset[]>(root, "presets");
  const byId = new Map(modes.map((m) => [m.id, m]));
  const presetEl = $("[data-preset]", root);
  const modeEl = $("[data-mode]", root);

  function pick(i: number) {
    const p = presets[i]!;
    for (const b of $$("[data-p]", root)) b.setAttribute("aria-pressed", String(Number(b.dataset.p) === i));
    for (const b of $$<HTMLButtonElement>(".mode", root)) b.dataset.on = String(p.m.includes(b.dataset.id!));
    presetEl.innerHTML = `<p class="micro"><code>ntm ensemble ${esc(p.n)} "…"</code></p><h4>${esc(p.d)}</h4><p>${esc(p.desc)}.</p><p class="strategy">Merged by the <code>${esc(p.s)}</code> strategy</p><ol class="mode-list">${p.m
      .map((id) => {
        const m = byId.get(id);
        return m ? `<li><code>${esc(m.code)}</code> ${esc(m.name)}</li>` : "";
      })
      .join("")}</ol>`;
  }
  function describe(id: string) {
    const m = byId.get(id);
    if (!m) return;
    modeEl.innerHTML = `<p class="micro">${esc(m.code)} · ${esc(m.cat)} · ${esc(m.tier)}</p><h4>${esc(m.name)}</h4><p>${esc(m.s)}</p>`;
  }

  root.addEventListener("click", (e) => {
    const t = e.target as Element;
    const p = t.closest<HTMLButtonElement>("[data-p]");
    if (p) return pick(Number(p.dataset.p));
    const m = t.closest<HTMLButtonElement>(".mode");
    if (m) describe(m.dataset.id!);
  });
  root.addEventListener("pointerover", (e) => {
    const m = (e.target as Element).closest<HTMLButtonElement>(".mode");
    if (m) describe(m.dataset.id!);
  });
  root.addEventListener("focusin", (e) => {
    const m = (e.target as Element).closest<HTMLButtonElement>(".mode");
    if (m) describe(m.dataset.id!);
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
