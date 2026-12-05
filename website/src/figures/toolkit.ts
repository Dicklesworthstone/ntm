import { $, $$ } from "./lib";

/** Optional tools: switch one off to read what NTM does without it. */
export default function mount(root: HTMLElement) {
  const cards = $$<HTMLLIElement>(".tk", root);
  const count = $("[data-count]", root);
  const set = (card: HTMLLIElement, on: boolean) => {
    card.dataset.on = String(on);
    card.querySelector<HTMLButtonElement>(".sw")!.setAttribute("aria-pressed", String(on));
  };
  const tally = () => {
    count.textContent = String(cards.filter((c) => c.dataset.on === "true").length);
  };
  root.addEventListener("click", (e) => {
    const t = e.target as Element;
    const sw = t.closest<HTMLButtonElement>(".sw");
    if (sw) {
      const card = sw.closest<HTMLLIElement>(".tk")!;
      set(card, card.dataset.on !== "true");
      tally();
      return;
    }
    const all = t.closest<HTMLButtonElement>("[data-all]");
    if (all) {
      for (const c of cards) set(c, all.dataset.all === "on");
      tally();
    }
  });
}
