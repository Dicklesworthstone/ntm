/**
 * Shared by the chapter figures that run NTM's Go in the browser (policy, rotation, handoff, encodings): the
 * timing badge and parity line src/chapters/_live.ts prints, and links that open a tab of the live console.
 */
import { $ } from "./lib";

/** The worker's clock reads in steps of 0.1 ms in most browsers, so one decimal is all it can honestly show. */
const fmt = (ms: number) => `${ms < 0.1 ? "<0.1" : ms < 10 ? ms.toFixed(1) : ms.toFixed(0)} ms · Go → wasm`;
export const same = (a: unknown, b: unknown) => JSON.stringify(a) === JSON.stringify(b);

export function marks(root: HTMLElement) {
  const parity = root.querySelector<HTMLElement>("[data-parity]");
  return {
    time(ms: number, key = "") {
      const b = root.querySelector<HTMLElement>(`[data-time${key ? `="${key}"` : ""}]`);
      if (!b) return;
      b.dataset.state = "live";
      $("[data-ms]", b).textContent = fmt(ms);
    },
    parity(state: "match" | "differ" | "yours" | "error", text?: string) {
      if (!parity) return;
      parity.dataset.state = state;
      parity.textContent = text ?? { match: "✓ Same answer as the build", differ: "Differs from the build", yours: "Your input, answered live", error: "" }[state];
    },
  };
}

/** Waits for a pause in typing before asking. */
export function soon<A extends unknown[]>(f: (...a: A) => void, ms = 140) {
  let t = 0;
  return (...a: A) => {
    clearTimeout(t);
    t = window.setTimeout(() => f(...a), ms);
  };
}

/**
 * Links marked data-live-tab go to #live as usual and then select that tab of the console. The console's own
 * script selects tabs; it starts as the console comes near (data-ready), so the click waits for it.
 */
export function liveLinks(root: HTMLElement) {
  for (const a of root.querySelectorAll<HTMLAnchorElement>("a[data-live-tab]"))
    a.addEventListener("click", () => {
      const fig = document.getElementById("fig-theater");
      const tab = document.getElementById(`th-tab-${a.dataset.liveTab}`);
      if (!fig || !tab) return;
      if (fig.hasAttribute("data-ready")) return tab.click();
      const mo = new MutationObserver(() => {
        if (!fig.hasAttribute("data-ready")) return;
        mo.disconnect();
        tab.click();
      });
      mo.observe(fig, { attributes: true, attributeFilter: ["data-ready"] });
      setTimeout(() => mo.disconnect(), 20000);
    });
}
