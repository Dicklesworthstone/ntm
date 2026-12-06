import { command, create, feedHtml, layout, MAX_PANES, MAX_PER_TYPE, ORDER, step, tally, windowHtml, type AgentKey } from "./_swarm-model";
import { calm, esc, onVisible } from "./lib";
import { words } from "../words";

export default function mount(root: HTMLElement) {
  const screen = root.querySelector<HTMLElement>(".screen")!;
  const cmd = root.querySelector<HTMLElement>("[data-cmd]")!;
  const copyCmd = cmd.parentElement!.querySelector<HTMLButtonElement>("[data-copy]");
  const terse = root.querySelector<HTMLElement>("[data-terse]")!;
  const pause = root.querySelector<HTMLButtonElement>("[data-pause]")!;
  const feed = root.querySelector<HTMLElement>("[data-feed]");
  let seen = "";
  const n = (k: string) => root.querySelector<HTMLElement>(`[data-n="${k}"]`)!;
  const bar = (k: string) => root.querySelector<HTMLElement>(`[data-bar="${k}"]`)!;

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

  function draw() {
    screen.innerHTML = windowHtml(swarm, cols);
    const t = tally(swarm);
    n("working").textContent = String(t.working);
    n("idle").textContent = String(t.idle);
    n("limited").textContent = String(t.limited);
    n("done").textContent = String(t.done);
    n("ready").textContent = String(t.ready);
    const total = Math.max(1, swarm.panes.length);
    bar("working").style.width = `${(t.working / total) * 100}%`;
    bar("idle").style.width = `${(t.idle / total) * 100}%`;
    bar("limited").style.width = `${(t.limited / total) * 100}%`;
    terse.textContent = t.terse;
    // Redraw the feed only when something new happened, so its entry animation plays once.
    const last = swarm.log.at(-1);
    const key = last ? `${swarm.log.length}:${last.tick}:${last.kind}:${last.pane}` : "";
    if (feed && key !== seen) {
      const fresh = seen !== "";
      seen = key;
      feed.innerHTML = feedHtml(swarm);
      if (fresh) feed.lastElementChild?.classList.add("new");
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
