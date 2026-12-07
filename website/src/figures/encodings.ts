/**
 * One system snapshot three ways: the JSON envelope from NTM's token corpus, the TOON NTM's own encoder
 * (internal/robot/toon.go, the engine's `toon`) makes of it live in this tab, and the markdown --robot-markdown
 * renders (read natively by engine/facts: internal/robot is not in the browser build). The page arrives with
 * every column printed; the browser then recomputes the TOON column and checks it against the printed one.
 */
import { $, $$, embedded, engine, latest, put, putText, type Engine } from "./lib";
import { liveLinks, marks, same } from "./_live";
import * as V from "./_encodings-view";

export default function mount(root: HTMLElement) {
  const snaps = embedded<V.Snapshot[]>(root, "snapshots");
  const m = marks(root);
  liveLinks(root);
  const col = (f: string) => $(`[data-col="${f}"]`, root);
  let i = 0;
  let e: Engine | undefined;

  // The engine's TOON for the printed snapshot leaves the printed columns as they are when it matches.
  function show(s: V.Snapshot, toon = { toon: s.toon, toon_tokens: s.toon_tokens }) {
    putText($("[data-out]", col("json")), s.json);
    put($("[data-meter]", col("json")), V.meter(s.json_tokens, s.json_tokens));
    putText($("[data-out]", col("toon")), toon.toon);
    put($("[data-meter]", col("toon")), V.meter(toon.toon_tokens, s.json_tokens));
    putText($("[data-out]", col("md")), s.markdown);
    put($("[data-meter]", col("md")), V.meter(s.markdown_tokens, s.json_tokens));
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
