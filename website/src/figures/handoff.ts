/**
 * A handoff file, read as NTM reads one (internal/handoff: parse, validate, score) and turned into the context
 * recovery puts at the top of a fresh agent's prompt (internal/recovery), by the engine's `handoff`. The page
 * arrives with each sample's answer printed at build (src/chapters/recover.ts); the browser recomputes it, and
 * answers every edit to the YAML and every change of when the next agent reads it.
 */
import { $, $$, embedded, engine, latest, put, putText, type DemoCalls, type Engine } from "./lib";
import { marks, same, soon } from "./_live";
import * as V from "./_handoff-view";

type In = DemoCalls["handoff"][0];
interface Sample {
  id: string;
  label: string;
  note?: string;
  input: In;
  output: V.HandoffOut;
}
interface Age {
  id: string;
  label: string;
  minutes: number;
}

export default function mount(root: HTMLElement) {
  const samples = embedded<Sample[]>(root, "handoffs");
  const ages = embedded<Age[]>(root, "ages");
  const noDate = embedded<string>(root, "nodate");
  const area = $<HTMLTextAreaElement>("[data-yaml]", root);
  const out = $("[data-prompt]", root);
  const q = $("[data-quality]", root);
  const valid = $("[data-valid]", root);
  const size = $("[data-bytes]", root);
  const note = $("[data-note]", root);
  const m = marks(root);
  let sample: Sample | undefined = samples[0];
  let age = ages[0]!;
  let e: Engine | undefined;

  // An answer that matches the one on show (the printed one, at first) leaves the nodes as they are.
  function show(o: V.HandoffOut) {
    put(out, V.prompt(o.injection.fresh_spawn));
    put(q, V.quality(o));
    put(valid, V.validity(o));
    putText(size, `${V.bytes(o.injection.fresh_spawn).toLocaleString("en-US")} of 2,000 bytes`);
    root.removeAttribute("data-error");
  }
  const ask = latest(
    (en: Engine, i: In) => en.timed.handoff(i).catch((err: Error) => err),
    (r) => {
      if (r instanceof Error) {
        // Mid-edit YAML is often not valid yet: keep the last answer and say what the parser said.
        root.dataset.error = "";
        valid.innerHTML = `<span class="hv no">${r.message.replaceAll("&", "&amp;").replaceAll("<", "&lt;")}</span>`;
        m.parity("error", "The YAML does not parse yet");
        return;
      }
      const [o, ms] = r;
      show(o);
      m.time(ms);
      m.parity(sample && age === ages[0] ? (same(o, sample.output) ? "match" : "differ") : "yours");
    },
  );
  const input = (): In => ({ yaml: area.value, now: V.readAt(area.value, age.minutes, noDate), path: sample?.input.path ?? "handoff.yaml" });
  const run = () => e && ask(e, input());

  for (const b of $$<HTMLButtonElement>("[data-sample]", root))
    b.addEventListener("click", () => {
      sample = samples.find((s) => s.id === b.dataset.sample)!;
      for (const o of $$("[data-sample]", root)) o.setAttribute("aria-pressed", String(o === b));
      area.value = sample.input.yaml;
      note.textContent = sample.note ?? "";
      if (age === ages[0]) show(sample.output);
      run();
    });
  for (const b of $$<HTMLButtonElement>("[data-age]", root))
    b.addEventListener("click", () => {
      age = ages.find((a) => a.id === b.dataset.age)!;
      for (const o of $$("[data-age]", root)) o.setAttribute("aria-pressed", String(o === b));
      run();
    });
  area.addEventListener(
    "input",
    soon(() => {
      sample = undefined;
      for (const o of $$("[data-sample]", root)) o.setAttribute("aria-pressed", "false");
      note.textContent = "your edit";
      run();
    }, 200),
  );

  engine()
    .then((en) => {
      e = en;
      root.dataset.live = "";
      run();
    })
    .catch((err) => console.error(err));
}
