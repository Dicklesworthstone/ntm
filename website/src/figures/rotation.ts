/**
 * Context rotation, driven by NTM's own Go: a pane's context climbs, sampled every 30 seconds; internal/context's
 * ExhaustionForecaster (the engine's `forecast`) raises its advisories on those readings; past the rotation
 * threshold, the rotation runs under internal/rotation's pane lifecycle lease (the engine's `lifecycle`), whose
 * steps and refusals are replayed on a fresh LifecycleCoordinator. The climb and what compaction frees are a
 * simulation; every advisory, state and refusal is NTM's answer. The page arrives with the default state printed
 * at build (src/chapters/recover.ts, drawn by _rotation-view); the browser recomputes it, and any rate the reader picks.
 */
import { $, $$, calm, embedded, engine, latest, put, slider, type Engine, type LifecycleStep } from "./lib";
import { marks, same } from "./_live";
import * as V from "./_rotation-view";

export { series } from "./_rotation-view";

interface Scenario {
  id: string;
  label: string;
  note?: string;
  input: { steps: LifecycleStep[] };
  output: V.Lifecycle;
}

export default function mount(root: HTMLElement) {
  const climb = embedded<V.Climb>(root, "climb");
  const printed = embedded<Record<"compact" | "rotate", V.Forecast>>(root, "forecasts");
  const scenarios = embedded<Scenario[]>(root, "scenarios");
  // The build drew the chart twice: wide, and narrower and taller for a phone, so its labels stay readable there.
  // CSS shows the one that fits; this script keeps that one up to date.
  const narrow = matchMedia("(max-width: 639px)").matches;
  const frame = narrow ? V.FRAMES.narrow : V.FRAMES.wide;
  const svg = $<SVGSVGElement>(`.rz-art[data-frame="${narrow ? "narrow" : "wide"}"]`, root);
  const ads = $("[data-ads]", root);
  const log = $("[data-log]", root);
  const say = $("[data-say]", root);
  const go = $<HTMLButtonElement>('[data-act="go"]', root);
  const weakBtn = $<HTMLButtonElement>('[data-toggle="nocompact"]', root);
  const fsm = $$("[data-s]", root);
  const m = marks(root);

  let rate = climb.rate;
  let weak = false;
  let s = V.series(climb, rate, weak);
  let fc: V.Forecast = printed.compact;
  let scen = scenarios.find((x) => x.id === "compact")!;
  let e: Engine | undefined;
  let timer = 0;
  let playing = false;
  const ok = { forecast: true, lease: true };
  const { x, y } = V.geometry(climb, frame);
  const at = (r: V.Reading) => r.tokens / r.context_limit;

  // The engine's forecast for the printed climb draws what the build printed, so then nothing is written.
  function draw() {
    put(svg, V.chart(climb, s, fc, frame));
    put(ads, V.advisories(s, fc));
  }
  /** Shows the readings up to k: the lines to there, the playhead, and the markers reached. */
  function show(k: number) {
    V.panes(climb, s).forEach(([a, b], g) => svg.querySelector(`[data-pane="${g}"]`)?.setAttribute("d", k < a ? "" : V.path(climb, s, frame, a, Math.min(k, b))));
    const r = s.readings[k];
    const head = svg.querySelector(".head");
    if (r && head) {
      head.setAttribute("cx", x(k).toFixed(1));
      head.setAttribute("cy", y(at(r)).toFixed(1));
      head.setAttribute("class", `head g${r.key === climb.key ? 1 : 2}`);
    }
    for (const el of [...svg.querySelectorAll<SVGElement>("[data-k]"), ...$$("[data-k]", ads)]) el.classList.toggle("on", Number(el.dataset.k) <= k);
  }
  function lane(upto: number) {
    log.innerHTML = V.steps(scen.input.steps, scen.output, upto);
    const { now, seen } = V.where(scen.output, upto);
    for (const li of fsm) {
      li.classList.toggle("now", li.dataset.s === now);
      li.classList.toggle("past", seen.has(li.dataset.s!) && li.dataset.s !== now);
    }
  }
  function pick(id: string) {
    scen = scenarios.find((x) => x.id === id)!;
    for (const b of $$<HTMLButtonElement>("[data-scen]", root)) b.setAttribute("aria-pressed", String(b.dataset.scen === id));
    lane(scen.output.steps.length - 1);
    if (e) askLease(e, structuredClone(scen.input.steps));
  }

  /* ---------- The engine: the forecast for the readings shown, and the lease story picked ---------- */
  function parity() {
    if (!ok.forecast || !ok.lease) m.parity("differ");
    else m.parity(rate === climb.rate ? "match" : "yours");
  }
  const askForecast = latest(
    (en: Engine, readings: V.Reading[]) => en.timed.forecast({ readings }),
    ([o, ms]) => {
      fc = o;
      m.time(ms, "forecast");
      ok.forecast = rate === climb.rate ? same(o, printed[weak ? "rotate" : "compact"]) : true;
      parity();
      if (!playing) draw();
    },
  );
  const askLease = latest(
    (en: Engine, steps: LifecycleStep[]) => en.timed.lifecycle({ steps }),
    ([o, ms]) => {
      m.time(ms, "lease");
      ok.lease = same(o, scen.output);
      parity();
    },
  );
  function recompute() {
    stop();
    s = V.series(climb, rate, weak);
    // The printed answer where there is one; elsewhere no markers until the engine's answer arrives.
    fc = rate === climb.rate ? printed[weak ? "rotate" : "compact"] : e ? fc : { forecasts: [] };
    draw();
    if (e) askForecast(e, s.readings);
  }

  /* ---------- A run: the climb replayed, each advisory read out, then the rotation step by step ---------- */
  type Frame = { k: number; say?: string; hold: number; step?: number };
  function frames(): Frame[] {
    const out: Frame[] = [];
    const byK = new Map(fc.forecasts.map((f) => [s.readings.findIndex((r) => r.observed_at === f.observed_at), f]));
    const seenLevel = new Set<string>();
    const stride = calm ? 3 : 1;
    const tick = calm ? 260 : 55;
    for (let k = 0; k < s.readings.length; k++) {
      const r = s.readings[k]!;
      const f = byK.get(k);
      if (f) {
        const again = seenLevel.has(f.level);
        seenLevel.add(f.level);
        const head = f.level === "urgent" ? `<b class="no-text">${again ? "Still urgent" : "Urgent"}</b>` : `<b class="warn-text">${again ? "Still warning" : "Warning"}</b>`;
        const tail = again ? "A reminder: at most one per five-minute window." : f.level === "urgent" ? "An advisory still: the rotation threshold decides when NTM acts." : "An advisory in the attention feed, while the agent keeps working.";
        out.push({ k, hold: 1300, say: `${head} at ${V.pct(f.usage)}: ${f.minutes_to_exhaustion.toFixed(1)} minutes left at ${V.num(f.tokens_per_minute)} tokens a minute. ${tail}` });
      } else if (k === s.trigger) {
        out.push({ k, hold: 1200, say: `Usage passed the ${V.pct(climb.threshold)} rotation threshold, so NTM rotates the pane.` });
        scen.output.steps.forEach((o, i) => {
          const st = scen.input.steps[i]!;
          let text = V.told(st, o);
          if (i === 0) text += ` <b>Compaction</b> first: NTM asks the agent to compact.`;
          if (st.op === "abort") text = `<b class="ok-text">Compaction verified:</b> usage fell to ${V.pct(climb.compact_to)}, so no hand-off is needed. ${text}`;
          if (weak && i === 1) text = `Compaction freed only ${Math.round((at(r) - climb.weak_to) * 100)} points, so NTM hands off. ${text}`;
          out.push({ k, step: i, hold: 1350, say: text });
        });
      } else if (k % stride === 0 || k === s.readings.length - 1) out.push({ k, hold: tick, say: s.trigger >= 0 && k > s.trigger ? undefined : `${V.pct(at(r))} of the context window used.` });
    }
    return out;
  }
  function stop() {
    clearTimeout(timer);
    playing = false;
    go.disabled = false;
  }
  function run() {
    stop();
    pick(weak ? "rotate" : "compact");
    const fs = frames();
    playing = true;
    go.disabled = true;
    lane(-1);
    let i = 0;
    const next = () => {
      const f = fs[i++];
      if (!f) {
        stop();
        show(s.readings.length - 1);
        lane(scen.output.steps.length - 1);
        say.innerHTML += " Press Run to replay.";
        return;
      }
      show(f.k);
      if (f.step !== undefined) lane(f.step);
      if (f.say !== undefined) say.innerHTML = f.say;
      timer = window.setTimeout(next, f.hold);
    };
    next();
  }

  go.addEventListener("click", run);
  $<HTMLButtonElement>('[data-act="reset"]', root).addEventListener("click", () => {
    stop();
    show(0);
    lane(-1);
    say.textContent = "Press Run.";
  });
  weakBtn.addEventListener("click", () => {
    weak = weakBtn.getAttribute("aria-pressed") !== "true";
    weakBtn.setAttribute("aria-pressed", String(weak));
    recompute();
    pick(weak ? "rotate" : "compact");
  });
  slider(root, "rate", (v) => `${V.num(v)} tok/min`, (v) => {
    rate = v;
    recompute();
  });
  for (const b of $$<HTMLButtonElement>("[data-scen]", root))
    b.addEventListener("click", () => {
      stop();
      pick(b.dataset.scen!);
    });

  engine()
    .then((en) => {
      e = en;
      root.dataset.live = "";
      askForecast(en, s.readings);
      askLease(en, structuredClone(scen.input.steps));
    })
    .catch((err) => console.error(err));
}
