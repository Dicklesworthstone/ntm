/**
 * The Protect chapter's policy figure: NTM's internal/policy, compiled to WebAssembly, takes each command apart
 * the way its hook does and rules on every piece (the engine's `explain`). The page arrives with the first
 * example's answer printed at build (engine/chapters); once the engine is up, every edit is answered live.
 */
import { $, $$, embedded, engine, engineStatus, esc, latest, type Engine } from "./lib";
import { liveLinks, marks, same } from "./_live";
import * as P from "./_policy-view";

interface Sample {
  id: string;
  label: string;
  input: { command: string };
  output: P.Explained;
}

export default function mount(root: HTMLElement) {
  const samples = embedded<Sample[]>(root, "explain");
  const input = $<HTMLInputElement>("[data-cmd]", root);
  const big = $("[data-verdict]", root);
  const reason = $("[data-reason]", root);
  const parts = $("[data-parts]", root);
  const count = $("[data-count]", root);
  const why = $("[data-why]", root);
  const rules = $$("[data-rule]", root);
  const status = engineStatus($("[data-engine]", root), "internal/policy");
  const m = marks(root);
  liveLinks(root);
  let sample: Sample | undefined = samples[0];
  let ask: ((cmd: string) => void) | undefined;

  function show(o: P.Explained) {
    const [cls, label] = P.verdict(o);
    big.className = `verdict-big ${cls}`;
    big.textContent = label;
    reason.innerHTML = esc(P.reason(o, input.value.trim() !== ""));
    parts.innerHTML = P.pieces(o);
    count.textContent = P.counted(o);
    why.innerHTML = P.why(o, rules.length);
    const hit = new Set(o.parts.map((p) => p.rule));
    for (const li of rules) {
      const i = Number(li.dataset.rule);
      if (i === o.rule_index) li.dataset.hit = "win";
      else if (hit.has(i)) li.dataset.hit = "also";
      else delete li.dataset.hit;
    }
  }
  const press = () => {
    for (const b of $$<HTMLButtonElement>("[data-x]", root)) b.setAttribute("aria-pressed", String(samples.find((s) => s.id === `p${b.dataset.x}`) === sample));
  };

  for (const b of $$<HTMLButtonElement>("[data-x]", root))
    b.addEventListener("click", () => {
      sample = samples.find((s) => s.id === `p${b.dataset.x}`)!;
      input.value = sample.input.command;
      press();
      show(sample.output);
      ask?.(input.value);
    });
  // The engine answers from its worker within a millisecond, so each keystroke is answered as it lands.
  input.addEventListener("input", () => {
    sample = samples.find((s) => s.input.command === input.value);
    press();
    ask?.(input.value);
  });

  engine()
    .then((e: Engine) => {
      ask = latest(
        (cmd: string) => e.timed.explain({ command: cmd }),
        ([o, ms]) => {
          show(o);
          m.time(ms);
          m.parity(sample ? (same(o, sample.output) ? "match" : "differ") : "yours");
        },
      );
      status.ok();
      root.dataset.live = "";
      ask(input.value);
    })
    .catch((err) => {
      console.error(err);
      status.fail();
      input.readOnly = true;
    });
}
