/**
 * One system snapshot three ways: the JSON envelope from NTM's token corpus, the TOON NTM's own encoder
 * (internal/robot/toon.go, the engine's `toon`) makes of it live in this tab, and the markdown --robot-markdown
 * renders (printed at build by engine/chapters: internal/robot is not in the browser build). The page arrives with
 * every column printed; the browser then recomputes the TOON column and checks it against the printed one.
 */
import { $, $$, embedded, engine, latest, type Engine } from "./lib";
import { liveLinks, marks, same } from "./_live";
import * as V from "./_encodings-view";

export default function mount(root: HTMLElement) {
  const snaps = embedded<V.Snapshot[]>(root, "snapshots");
  const m = marks(root);
  liveLinks(root);
  const col = (f: string) => $(`[data-col="${f}"]`, root);
  let i = 0;
  let e: Engine | undefined;

  function show(s: V.Snapshot, toon = { toon: s.toon, toon_tokens: s.toon_tokens }) {
    $("[data-out]", col("json")).textContent = s.json;
    $("[data-meter]", col("json")).innerHTML = V.meter(s.json_tokens, s.json_tokens);
    $("[data-out]", col("toon")).textContent = toon.toon;
    $("[data-meter]", col("toon")).innerHTML = V.meter(toon.toon_tokens, s.json_tokens);
    $("[data-out]", col("md")).textContent = s.markdown;
    $("[data-meter]", col("md")).innerHTML = V.meter(s.markdown_tokens, s.json_tokens);
  }
  const ask = latest(
    (en: Engine, json: string) => en.timed.toon({ json }),
    ([o, ms]) => {
      const s = snaps[i]!;
      show(s, o);
      m.time(ms);
      m.parity(same(o, { toon: s.toon, json_tokens: s.json_tokens, toon_tokens: s.toon_tokens }) ? "match" : "differ");
    },
  );
  for (const b of $$<HTMLButtonElement>("[data-snap]", root))
    b.addEventListener("click", () => {
      i = Number(b.dataset.snap);
      for (const o of $$("[data-snap]", root)) o.setAttribute("aria-pressed", String(o === b));
      show(snaps[i]!);
      if (e) ask(e, snaps[i]!.json);
    });

  engine()
    .then((en) => {
      e = en;
      root.dataset.live = "";
      ask(en, snaps[i]!.json);
    })
    .catch((err) => console.error(err));
}
