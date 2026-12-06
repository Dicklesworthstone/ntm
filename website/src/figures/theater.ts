/**
 * The live console under the hero (#live, printed by src/theater.ts). The page arrives with each tab's first
 * answer already printed, computed at build time by the same Go (engine/theater); this module starts the engine
 * in its worker as the section comes near, then answers every sample, edit and click with NTM's code running in
 * the browser, timing each call and checking each sample's answer against the printed one.
 */
import samples from "../generated/theater.json";
import * as V from "./_theater-view";
import { $, $$, engine, type Engine } from "./lib";

const T = samples as unknown as V.Theater;

/** Shows only the newest answer: one that arrives after a newer question was asked is dropped. */
function newest<A extends unknown[], R>(ask: (...a: A) => Promise<R>, show: (r: R) => void, oops: (e: Error) => void) {
  let n = 0;
  return (...a: A) => {
    const k = ++n;
    ask(...a).then(
      (r) => k === n && show(r),
      (e: Error) => k === n && oops(e),
    );
  };
}
/** Waits for a pause in typing before asking: answers come in well under a frame, but drawing each keystroke's is wasted work. */
function soon<A extends unknown[]>(f: (...a: A) => void, ms = 110) {
  let t = 0;
  return (...a: A) => {
    clearTimeout(t);
    t = window.setTimeout(() => f(...a), ms);
  };
}
const same = (a: unknown, b: unknown) => JSON.stringify(a) === JSON.stringify(b);
/** The worker's clock reads in steps of 0.1 ms in most browsers, so one decimal is all it can honestly show. */
const fmt = (ms: number) => `${ms < 0.1 ? "<0.1" : ms < 10 ? ms.toFixed(1) : ms.toFixed(0)} ms · Go → wasm`;

export default function mount(root: HTMLElement) {
  const started = performance.now();
  const live = engine();
  const pill = $("[data-live]", root);
  live.then(
    () => {
      pill.dataset.state = "live";
      $("span", pill).textContent = `Live · engine up in ${Math.round(performance.now() - started)} ms`;
    },
    (err) => console.error(err),
  );

  /** A panel's shared parts: its timing badge(s), size readout and parity line. */
  function parts(panel: HTMLElement) {
    const parity = $("[data-parity]", panel);
    return {
      time(ms: number, key = "") {
        const b = $(`[data-time${key ? `="${key}"` : ""}]`, panel);
        b.dataset.state = "live";
        $("[data-ms]", b).textContent = fmt(ms);
      },
      size(s: string) {
        $("[data-size]", panel).textContent = V.bytes(s);
        $("[data-lines]", panel).textContent = V.lines(s);
      },
      parity(state: "match" | "differ" | "yours" | "error", text?: string) {
        parity.dataset.state = state;
        parity.textContent = text ?? { match: "✓ Same answer as the build", differ: "Differs from the build", yours: "Your input, answered live", error: "" }[state];
      },
    };
  }
  const press = (panel: HTMLElement, attr: string, id: string | null) => {
    for (const c of $$<HTMLButtonElement>(`[data-${attr}]`, panel)) c.setAttribute("aria-pressed", String(c.dataset[attr] === id));
  };

  /* ---------- 1. Read a pane ---------- */
  function pane(panel: HTMLElement) {
    const p = parts(panel);
    const area = $<HTMLTextAreaElement>("[data-input]", panel);
    const agent = $<HTMLSelectElement>("[data-agent]", panel);
    const note = $("[data-note]", panel);
    const out = $("[data-result]", panel);
    let sample: V.Sample<V.PaneIn, V.PaneOut> | undefined = T.pane[0];
    const ask = newest(
      (e: Engine, capture: string, agent_type: string) =>
        Promise.all([e.timed.parse(capture, agent_type), e.timed.paneHealth({ capture, agent_type })]).then(
          ([[parse, a], [health, b]]): [V.PaneOut, number] => [{ parse: JSON.parse(parse) as V.Reading, health }, a + b],
        ),
      ([o, ms]) => {
        out.innerHTML = V.paneResult(o);
        p.time(ms);
        p.parity(sample ? (same(o, sample.output) ? "match" : "differ") : "yours");
      },
      (err) => p.parity("error", err.message),
    );
    const run = () => {
      p.size(area.value);
      void live.then((e) => ask(e, area.value, agent.value));
    };
    for (const c of $$<HTMLButtonElement>("[data-sample]", panel))
      c.addEventListener("click", () => {
        sample = T.pane.find((s) => s.id === c.dataset.sample)!;
        press(panel, "sample", sample.id);
        area.value = sample.input.capture;
        agent.value = sample.input.agent_type;
        note.textContent = sample.note ?? "";
        out.innerHTML = V.paneResult(sample.output);
        run();
      });
    const edited = soon(() => {
      sample = undefined;
      press(panel, "sample", null);
      note.textContent = "your capture";
      run();
    });
    area.addEventListener("input", edited);
    agent.addEventListener("change", edited);
    return run;
  }

  /* ---------- 2. Hand out work ---------- */
  function assign(panel: HTMLElement) {
    const p = parts(panel);
    const board = $("[data-board]", panel);
    const note = $("[data-note]", panel);
    const out = $("[data-result]", panel);
    let sample: V.Sample<V.HandIn, V.HandOut> | undefined = T.assign[0];
    let input: V.HandIn = structuredClone(sample!.input);
    let focus: string | null = null;
    const draw = (o: V.HandOut) => {
      board.innerHTML = V.handInput(input, o);
      out.innerHTML = V.handResult(input, o);
      if (focus) board.querySelector<HTMLElement>(focus)?.focus();
      focus = null;
    };
    const ask = newest(
      (e: Engine, i: V.HandIn) => e.timed.handOut(i),
      ([o, ms]) => {
        draw(o);
        p.time(ms);
        p.parity(sample ? (same(o, sample.output) ? "match" : "differ") : "yours");
      },
      (err) => p.parity("error", err.message),
    );
    const run = () => {
      p.size(JSON.stringify(input));
      const i = structuredClone(input);
      void live.then((e) => ask(e, i));
    };
    for (const c of $$<HTMLButtonElement>("[data-sample]", panel))
      c.addEventListener("click", () => {
        sample = T.assign.find((s) => s.id === c.dataset.sample)!;
        press(panel, "sample", sample.id);
        input = structuredClone(sample.input);
        note.textContent = sample.note ?? "";
        draw(sample.output);
        run();
      });
    board.addEventListener("click", (ev) => {
      const t = ev.target as Element;
      const bead = t.closest<HTMLElement>("[data-bead]");
      const pane = t.closest<HTMLElement>("[data-agent]");
      if (bead) {
        const b = input.beads.find((x) => x.id === bead.dataset.bead);
        if (!b) return;
        b.status = b.status === "closed" ? "open" : "closed";
        focus = `[data-bead="${CSS.escape(b.id)}"]`;
      } else if (pane) {
        const a = input.agents.find((x) => x.id === pane.dataset.agent);
        if (!a) return;
        a.idle = !a.idle;
        a.active_assignments = a.idle ? 0 : 1;
        focus = `[data-agent="${CSS.escape(a.id)}"]`;
      } else return;
      sample = undefined;
      press(panel, "sample", null);
      run();
    });
    return run;
  }

  /* ---------- 3. Guard the shell ---------- */
  function policy(panel: HTMLElement) {
    const p = parts(panel);
    const input = $<HTMLInputElement>("[data-input]", panel);
    const out = $("[data-result]", panel);
    let sample: V.Sample<{ command: string }, V.Verdict> | undefined = T.policy[0];
    const ask = newest(
      (e: Engine, cmd: string) => e.timed.check(cmd).then(([json, ms]): [V.Verdict, number] => [JSON.parse(json) as V.Verdict, ms]),
      ([v, ms]) => {
        out.innerHTML = V.policyResult(v, input.value);
        p.time(ms);
        p.parity(sample ? (same(v, sample.output) ? "match" : "differ") : "yours");
      },
      (err) => p.parity("error", err.message),
    );
    const run = () => {
      p.size(input.value);
      void live.then((e) => ask(e, input.value));
    };
    for (const c of $$<HTMLButtonElement>("[data-sample]", panel))
      c.addEventListener("click", () => {
        sample = T.policy.find((s) => s.id === c.dataset.sample)!;
        press(panel, "sample", sample.id);
        input.value = sample.input.command;
        out.innerHTML = V.policyResult(sample.output, sample.input.command);
        run();
      });
    input.addEventListener(
      "input",
      soon(() => {
        sample = T.policy.find((s) => s.input.command === input.value);
        press(panel, "sample", sample?.id ?? null);
        run();
      }),
    );
    return run;
  }

  /* ---------- 4. Scrub secrets ---------- */
  function redact(panel: HTMLElement) {
    const p = parts(panel);
    const area = $<HTMLTextAreaElement>("[data-input]", panel);
    const out = $("[data-result]", panel);
    let sample: V.Sample<{ text: string }, V.RedactOut> | undefined = T.redact[0];
    let mode: "redact" | "warn" | "block" = "redact";
    const ask = newest(
      (e: Engine, text: string, m: typeof mode) => e.timed.redact({ text, mode: m }),
      ([o, ms]) => {
        out.innerHTML = V.redactResult(o);
        p.time(ms);
        p.parity(sample && mode === "redact" ? (same(o, sample.output) ? "match" : "differ") : "yours");
      },
      (err) => p.parity("error", err.message),
    );
    const run = () => {
      p.size(area.value);
      void live.then((e) => ask(e, area.value, mode));
    };
    for (const c of $$<HTMLButtonElement>("[data-sample]", panel))
      c.addEventListener("click", () => {
        sample = T.redact.find((s) => s.id === c.dataset.sample)!;
        press(panel, "sample", sample.id);
        area.value = sample.input.text;
        if (mode === "redact") out.innerHTML = V.redactResult(sample.output);
        run();
      });
    for (const b of $$<HTMLButtonElement>("[data-mode]", panel))
      b.addEventListener("click", () => {
        mode = b.dataset.mode as typeof mode;
        press(panel, "mode", mode);
        run();
      });
    area.addEventListener(
      "input",
      soon(() => {
        sample = undefined;
        press(panel, "sample", null);
        run();
      }),
    );
    return run;
  }

  /* ---------- 5. Talk in TOON ---------- */
  function toon(panel: HTMLElement) {
    const p = parts(panel);
    const area = $<HTMLTextAreaElement>("[data-input]", panel);
    const note = $("[data-note]", panel);
    const out = $("[data-result]", panel);
    let sample: V.Sample<{ json: string }, V.ToonOut> | undefined = T.toon[0];
    const ask = newest(
      (e: Engine, json: string) => e.timed.toon({ json }),
      ([o, ms]) => {
        out.innerHTML = V.toonResult(o);
        p.time(ms);
        p.parity(sample ? (same(o, sample.output) ? "match" : "differ") : "yours");
      },
      // Mid-edit the JSON is often not valid yet: keep the last answer and say what's wrong.
      (err) => p.parity("error", err.message.replace(/^json: /, "JSON: ")),
    );
    const run = () => {
      p.size(area.value);
      void live.then((e) => ask(e, area.value));
    };
    for (const c of $$<HTMLButtonElement>("[data-sample]", panel))
      c.addEventListener("click", () => {
        sample = T.toon.find((s) => s.id === c.dataset.sample)!;
        press(panel, "sample", sample.id);
        area.value = sample.input.json;
        note.textContent = sample.note ?? "";
        out.innerHTML = V.toonResult(sample.output);
        run();
      });
    area.addEventListener(
      "input",
      soon(() => {
        sample = undefined;
        press(panel, "sample", null);
        note.textContent = "your JSON";
        run();
      }, 160),
    );
    return run;
  }

  /* ---------- 6. Reservations ---------- */
  function locks(panel: HTMLElement) {
    const p = parts(panel);
    const a = $<HTMLInputElement>("[data-a]", panel);
    const b = $<HTMLInputElement>("[data-b]", panel);
    const ovOut = $('[data-result="overlap"]', panel);
    const board = $("[data-board]", panel);
    const dlOut = $('[data-result="deadlock"]', panel);
    let ov: V.Sample<V.OverlapIn, V.OverlapOut> | undefined = T.overlap[0];
    let dl: V.Sample<V.DeadIn, V.DeadOut> | undefined = T.deadlock[0];
    let edges = structuredClone(dl!.input.edges);
    const askOverlap = newest(
      (e: Engine, i: V.OverlapIn) => e.timed.globOverlap(i),
      ([o, ms]) => {
        ovOut.innerHTML = V.overlapResult(o, ov?.want);
        p.time(ms, "overlap");
        p.parity(ov ? (same(o, ov.output) ? "match" : "differ") : "yours");
      },
      (err) => p.parity("error", err.message),
    );
    const askDead = newest(
      (e: Engine, i: V.DeadIn) => e.timed.detectDeadlocks(i),
      ([o, ms]) => {
        board.innerHTML = V.deadInput({ edges, now: T.now }, o);
        dlOut.innerHTML = V.deadResult(o);
        p.time(ms, "deadlock");
        p.parity(dl ? (same(o, dl.output) ? "match" : "differ") : "yours");
      },
      (err) => p.parity("error", err.message),
    );
    const runOverlap = () => {
      p.size(a.value + b.value);
      const i = { a: a.value, b: b.value };
      void live.then((e) => askOverlap(e, i));
    };
    const runDead = () => {
      const i = { edges: structuredClone(edges), now: T.now };
      void live.then((e) => askDead(e, i));
    };
    for (const c of $$<HTMLButtonElement>("[data-overlap]", panel))
      c.addEventListener("click", () => {
        ov = T.overlap.find((s) => s.id === c.dataset.overlap)!;
        press(panel, "overlap", ov.id);
        a.value = ov.input.a;
        b.value = ov.input.b;
        ovOut.innerHTML = V.overlapResult(ov.output, ov.want);
        runOverlap();
      });
    const typed = soon(() => {
      ov = T.overlap.find((s) => s.input.a === a.value && s.input.b === b.value);
      press(panel, "overlap", ov?.id ?? null);
      runOverlap();
    });
    a.addEventListener("input", typed);
    b.addEventListener("input", typed);
    for (const c of $$<HTMLButtonElement>("[data-deadlock]", panel))
      c.addEventListener("click", () => {
        dl = T.deadlock.find((s) => s.id === c.dataset.deadlock)!;
        press(panel, "deadlock", dl.id);
        edges = structuredClone(dl.input.edges);
        board.innerHTML = V.deadInput(dl.input, dl.output);
        dlOut.innerHTML = V.deadResult(dl.output);
        runDead();
      });
    // Clicking a wait releases it: the agent stops waiting, and the detector runs again.
    board.addEventListener("click", (ev) => {
      const w = (ev.target as Element).closest<HTMLElement>("[data-edge]");
      if (!w) return;
      edges.splice(Number(w.dataset.edge), 1);
      dl = undefined;
      press(panel, "deadlock", null);
      runDead();
    });
    return () => {
      runOverlap();
      runDead();
    };
  }

  /* ---------- Tabs ---------- */
  const controllers: Record<string, (panel: HTMLElement) => () => void> = { pane, assign, policy, redact, toon, locks };
  const runs = new Map<string, () => void>();
  for (const panel of $$("[data-panel]", root)) runs.set(panel.dataset.panel!, controllers[panel.dataset.panel!]!(panel));
  const asked = new Set<string>();
  /** A tab's first live answer: the engine recomputes the printed sample, with its timing and the parity check. */
  const first = (id: string) => {
    if (asked.has(id)) return;
    asked.add(id);
    runs.get(id)?.();
  };
  const tabs = $$<HTMLButtonElement>("[data-tab]", root);
  function select(tab: HTMLButtonElement, focus = false) {
    for (const t of tabs) {
      const on = t === tab;
      t.setAttribute("aria-selected", String(on));
      t.tabIndex = on ? 0 : -1;
      $(`#${t.getAttribute("aria-controls")}`, root).toggleAttribute("data-on", on);
    }
    if (focus) tab.focus();
    tab.scrollIntoView({ block: "nearest", inline: "nearest" });
    first(tab.dataset.tab!);
  }
  for (const t of tabs) t.addEventListener("click", () => select(t));
  $("[role=tablist]", root).addEventListener("keydown", (e) => {
    const i = tabs.indexOf(document.activeElement as HTMLButtonElement);
    if (i < 0) return;
    const j = { ArrowRight: i + 1, ArrowLeft: i - 1, Home: 0, End: tabs.length - 1 }[e.key];
    if (j === undefined) return;
    e.preventDefault();
    select(tabs[(j + tabs.length) % tabs.length]!, true);
  });
  first(tabs.find((t) => t.getAttribute("aria-selected") === "true")?.dataset.tab ?? "pane");
}
