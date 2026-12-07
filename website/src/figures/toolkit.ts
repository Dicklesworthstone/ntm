import { $, $$, put, putText } from "./lib";

/**
 * Optional tools around NTM and tmux: point at or tap a tool to read, in the hub, what it adds and what NTM does
 * without it; switch one off to see the swarm without it.
 */
export default function mount(root: HTMLElement) {
  const cards = $$<HTMLLIElement>(".tk", root);
  const count = $("[data-count]", root);
  const detail = $("[data-detail]", root);
  const part = (k: string) => $(`[data-d="${k}"]`, detail);
  const set = (card: HTMLLIElement, on: boolean) => {
    card.dataset.on = String(on);
    card.querySelector<HTMLButtonElement>(".sw")!.setAttribute("aria-pressed", String(on));
    root.querySelector(`[data-spoke="${card.dataset.i}"]`)?.classList.toggle("off", !on);
  };
  const tally = () => {
    count.textContent = String(cards.filter((c) => c.dataset.on === "true").length);
  };
  /** The hub shows the tool picked: its area, name, what it adds and what NTM does without it. */
  function pick(card: HTMLLIElement) {
    for (const c of cards) c.classList.toggle("picked", c === card);
    for (const l of $$("[data-spoke]", root)) l.classList.toggle("picked", l.dataset.spoke === card.dataset.i);
    detail.style.setProperty("--k", card.style.getPropertyValue("--k"));
    detail.dataset.on = card.dataset.on;
    // Mounting, and pointing at the tool already shown, write nothing.
    putText(part("area"), $(".tk-area", card).textContent!);
    putText(part("name"), $(".tk-name", card).textContent!);
    put(part("does"), $(".tk-with", card).innerHTML);
    put(part("without"), $(".tk-without", card).innerHTML.replace(/^\s*<b>[^<]*<\/b>\s*/, ""));
  }

  root.addEventListener("click", (e) => {
    const t = e.target as Element;
    const sw = t.closest<HTMLButtonElement>(".sw");
    if (sw) {
      const card = sw.closest<HTMLLIElement>(".tk")!;
      set(card, card.dataset.on !== "true");
      tally();
      pick(card);
      return;
    }
    const all = t.closest<HTMLButtonElement>("[data-all]");
    if (all) {
      for (const c of cards) set(c, all.dataset.all === "on");
      tally();
      return;
    }
    const card = t.closest<HTMLLIElement>(".tk");
    if (card && !t.closest("a")) pick(card);
  });
  root.addEventListener("pointerover", (e) => {
    const card = (e.target as Element).closest<HTMLLIElement>(".tk");
    if (card && (e as PointerEvent).pointerType === "mouse") pick(card);
  });
  root.addEventListener("focusin", (e) => {
    const card = (e.target as Element).closest<HTMLLIElement>(".tk");
    if (card) pick(card);
  });
  pick(cards[0]!);
}
