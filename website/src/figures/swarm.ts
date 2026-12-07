import { command, create, ctxHtml, feedHtml, layout, lineHtml, MAX_PANES, MAX_PER_TYPE, ORDER, paneText, stateHtml, statusText, step, tally, taskHtml, windowHtml, type AgentKey, type Pane } from "./_swarm-model";
import { calm, esc, onVisible, putText } from "./lib";
import { words } from "../words";

/** A pane as drawn: its nodes and what they show, so a step rewrites only what changed. */
interface Drawn {
  el: HTMLElement;
  head: HTMLElement;
  body: HTMLElement;
  log: HTMLElement;
  state: Pane["state"];
  task: string | undefined;
  ctx: number;
}

export default function mount(root: HTMLElement) {
  const screen = root.querySelector<HTMLElement>(".screen")!;
  const cmd = root.querySelector<HTMLElement>("[data-cmd]")!;
  const copyCmd = cmd.parentElement!.querySelector<HTMLButtonElement>("[data-copy]");
  const terse = root.querySelector<HTMLElement>("[data-terse]")!;
  const pause = root.querySelector<HTMLButtonElement>("[data-pause]")!;
  const feed = root.querySelector<HTMLElement>("[data-feed]");
  let seen = "";
  const n = (k: string) => root.querySelector<HTMLElement>(`[data-n="${k}"]`)!;
  const bar = (k: string) => root.querySelector<HTMLElement>(`.tallybar > [data-bar="${k}"]`)!;

  const counts = Object.fromEntries(
    [...root.querySelectorAll<HTMLElement>(".stepper")].map((el) => [el.dataset.agent, Number(el.querySelector("output")!.textContent)]),
  ) as Record<AgentKey, number>;
  const swarm = create(counts);

  // A phone gets at most two columns of panes, so each pane stays wide enough to read.
  const maxCols = () => (screen.clientWidth < 560 ? 2 : 4);
  let cols = maxCols();
  new ResizeObserver(() => {
    if (maxCols() !== cols) {
      cols = maxCols();
      draw();
    }
  }).observe(screen);

  // A step adds a line or two to most panes. Rewriting the whole window for that restyled, laid out and re-read
  // (for accessibility) every pane each time, so the window is drawn whole only when its panes or columns change,
  // and otherwise patched pane by pane.
  let shape = "";
  let drawn: Drawn[] = [];
  let status: HTMLElement;
  function whole() {
    screen.innerHTML = windowHtml(swarm, cols);
    status = screen.querySelector<HTMLElement>(".ts-right")!;
    drawn = [...screen.querySelectorAll<HTMLElement>(".pane")].map((el, i) => {
      const p = swarm.panes[i]!;
      const head = el.firstElementChild as HTMLElement;
      const body = head.nextElementSibling as HTMLElement;
      return { el, head, body, log: body.lastElementChild as HTMLElement, state: p.state, task: paneText(p).task, ctx: p.ctx };
    });
  }
  function patch(d: Drawn, p: Pane) {
    const { task, log } = paneText(p);
    if (p.state !== d.state) d.el.className = `pane s-${p.state}`;
    // A working pane's chip is drawn anew each step, which restarts its pulse, as rewriting the window did.
    if (p.state !== d.state || p.state === "working") d.head.lastElementChild!.outerHTML = stateHtml(p.state);
    d.state = p.state;
    // The log scrolls, but its lines stay where they are: a drawn line that moves counts as a layout shift. The log
    // sits at the bottom of the pane, so its lines take the new text in place and lines come and go at the top. The
    // task line comes or goes with a new log, which is then drawn anew rather than pushed down or pulled up.
    if ((task === undefined) !== (d.task === undefined)) {
      d.body.innerHTML = `${task === undefined ? "" : taskHtml(task)}<div class="log">${log.map(lineHtml).join("")}</div>`;
      d.log = d.body.lastElementChild as HTMLElement;
    } else {
      if (task !== undefined) putText(d.body.firstElementChild!, task);
      const more = log.length - d.log.childElementCount;
      if (more > 0) d.log.insertAdjacentHTML("afterbegin", log.slice(0, more).map(lineHtml).join(""));
      for (let j = more; j < 0; j++) d.log.firstElementChild!.remove();
      const lines = d.log.children;
      for (let j = Math.max(0, more); j < log.length; j++) putText(lines[j]!, log[j] || "\xa0");
    }
    d.task = task;
    // A new bar rather than a new width: a freshly drawn bar never ran its width transition, so this one must not either.
    if (p.ctx !== d.ctx) d.el.lastElementChild!.outerHTML = ctxHtml(p.ctx);
    d.ctx = p.ctx;
  }

  // The tally bars. At rest each is laid out at its width, on whole pixels, as the build printed it. When the counts
  // change, a copy made of transforms slides from the old widths to the new on the compositor, with the 0.5 s ease
  // the width transition had, while the bars wait hidden at their new widths. Each bar of the copy is a full-width
  // strip whose right edge sits where the bar ends, offset by the bars before it (as the flex row places them), and
  // the strips stack with the first bar on top: every edge moves as it did, and only by translation, which the
  // compositor draws without resampling.
  const tallybar = bar("working").parentElement!;
  tallybar.insertAdjacentHTML("afterbegin", '<span class="tb-move"><span><span><i data-bar="limited"></i></span><i data-bar="idle"></i></span><i data-bar="working"></i></span>');
  const move = tallybar.firstElementChild!;
  const [afterWorking, afterIdle] = [...move.querySelectorAll<HTMLElement>("span")];
  const strip = (k: string) => move.querySelector<HTMLElement>(`[data-bar="${k}"]`)!;
  let widths = "";
  let still = 0;
  function bars(working: number, idle: number, limited: number) {
    const now = `${working} ${idle} ${limited}`;
    if (now === widths) return;
    const moved = widths !== "";
    widths = now;
    bar("working").style.width = `${working * 100}%`;
    bar("idle").style.width = `${idle * 100}%`;
    bar("limited").style.width = `${limited * 100}%`;
    afterWorking!.style.transform = `translateX(${working * 100}%)`;
    afterIdle!.style.transform = `translateX(${idle * 100}%)`;
    strip("working").style.transform = `translateX(${(working - 1) * 100}%)`;
    strip("idle").style.transform = `translateX(${(idle - 1) * 100}%)`;
    strip("limited").style.transform = `translateX(${(limited - 1) * 100}%)`;
    if (!moved) return;
    tallybar.classList.add("moving");
    clearTimeout(still);
    still = window.setTimeout(() => tallybar.classList.remove("moving"), 500);
  }

  function draw() {
    const next = `${cols} ${swarm.panes.map((p) => p.type + p.n + p.name).join(" ")}`;
    if (next !== shape) {
      shape = next;
      whole();
    } else {
      swarm.panes.forEach((p, i) => patch(drawn[i]!, p));
      // The status ends flush right, so new text of another length would move its start: a new span is not a shift.
      const text = statusText(swarm);
      if (status.textContent !== text) {
        const next = status.cloneNode() as HTMLElement;
        next.textContent = text;
        status.replaceWith(next);
        status = next;
      }
    }
    const t = tally(swarm);
    putText(n("working"), String(t.working));
    putText(n("idle"), String(t.idle));
    putText(n("limited"), String(t.limited));
    putText(n("done"), String(t.done));
    putText(n("ready"), String(t.ready));
    const total = Math.max(1, swarm.panes.length);
    bars(t.working / total, t.idle / total, t.limited / total);
    putText(terse, t.terse);
    // Redraw the feed only when something new happened, so its entry animation plays once.
    const last = swarm.log.at(-1);
    const key = last ? `${swarm.log.length}:${last.tick}:${last.kind}:${last.pane}` : "";
    if (feed && key !== seen) {
      const fresh = seen !== "";
      seen = key;
      feed.innerHTML = feedHtml(swarm);
      // The new entry's green wash is an element of its own (hero.css): as a pseudo-element of the rising entry it
      // was restyled with it every frame and restarted on the compositor each time, which kept the main thread busy.
      const li = feed.lastElementChild;
      if (fresh && li) {
        li.classList.add("new");
        li.insertAdjacentHTML("afterbegin", '<i class="wash"></i>');
      }
    }
  }

  function setCounts() {
    const line = command(swarm.counts);
    cmd.innerHTML = words(esc(line));
    if (copyCmd) copyCmd.dataset.copy = line;
    for (const el of root.querySelectorAll<HTMLElement>(".stepper")) {
      const type = el.dataset.agent as AgentKey;
      const v = swarm.counts[type];
      el.querySelector("output")!.textContent = String(v);
      const total = ORDER.reduce((a, k) => a + swarm.counts[k], 0);
      el.querySelector<HTMLButtonElement>('[data-d="-1"]')!.disabled = v === 0 || total <= 1;
      el.querySelector<HTMLButtonElement>('[data-d="1"]')!.disabled = v >= MAX_PER_TYPE || total >= MAX_PANES;
    }
    layout(swarm);
    draw();
  }

  root.addEventListener("click", (e) => {
    const b = (e.target as Element).closest<HTMLButtonElement>(".stepper button");
    if (!b) return;
    const type = b.closest<HTMLElement>(".stepper")!.dataset.agent as AgentKey;
    swarm.counts[type] = Math.max(0, Math.min(MAX_PER_TYPE, swarm.counts[type] + Number(b.dataset.d)));
    setCounts();
  });

  // With reduced motion asked for, the session holds still until the reader presses play.
  let paused = calm;
  let visible = false;
  let timer = 0;
  const period = calm ? 1600 : 720;
  const label = () => {
    pause.setAttribute("aria-pressed", String(paused));
    pause.setAttribute("aria-label", paused ? "Resume the demo" : "Pause the demo");
  };
  label();
  const run = () => {
    clearInterval(timer);
    if (!paused && visible && !document.hidden)
      timer = window.setInterval(() => {
        step(swarm);
        draw();
      }, period);
  };
  pause.addEventListener("click", () => {
    paused = !paused;
    label();
    run();
  });
  document.addEventListener("visibilitychange", run);
  onVisible(root, (v) => {
    visible = v;
    run();
  });
  setCounts();
}
