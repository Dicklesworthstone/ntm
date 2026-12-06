/**
 * Shared by everything that runs NTM's Go in the browser, the live console and each chapter figure that runs the
 * engine: the timing badge and parity line src/chapters/_live.ts prints, a pause before asking while someone
 * types, and links that open a tab of the live console.
 */
import { $ } from "./lib";

/** The worker's clock reads in steps of 0.1 ms in most browsers, so one decimal is all it can show. */
const fmt = (ms: number) => `${ms < 0.1 ? "<0.1" : ms < 10 ? ms.toFixed(1) : ms.toFixed(0)} ms · Go → wasm`;
export const same = (a: unknown, b: unknown) => JSON.stringify(a) === JSON.stringify(b);

export type Parity = "match" | "differ" | "yours" | "error" | "build";
const PARITY: Record<Parity, string> = {
  match: "✓ Same answer as the build",
  differ: "Differs from the build",
  yours: "Your input, answered live",
  error: "",
  build: "Printed at build by the same Go",
};

/** The marks inside root: its timing badges (one per key) and its parity line. */
export function marks(root: HTMLElement) {
  const parity = root.querySelector<HTMLElement>("[data-parity]");
  return {
    /** The badge reads the Go call's time (and, when it changes, what ran); with no time it goes back to "printed at build". */
    time(ms: number | undefined, key = "", runs?: string) {
      const b = root.querySelector<HTMLElement>(`[data-time${key ? `="${key}"` : ""}]`);
      if (!b) return;
      b.dataset.state = ms === undefined ? "" : "live";
      $("[data-ms]", b).textContent = ms === undefined ? "printed at build" : fmt(ms);
      if (runs !== undefined) $("[data-runs]", b).textContent = runs;
    },
    parity(state: Parity, text?: string) {
      if (!parity) return;
      parity.dataset.state = state;
      parity.textContent = text ?? PARITY[state];
    },
  };
}

/** Waits for a pause in typing before asking: answers come in well under a frame, but drawing each keystroke's is wasted work. */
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
