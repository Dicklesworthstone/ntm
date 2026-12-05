import { $, $$, calm } from "./lib";

/**
 * One pane's context usage over a long task. Thresholds from docs/context-forecast.md
 * (warning above 70% with under 15 minutes left, urgent above 75% with under 8), the rotation
 * states from internal/rotation/fsm.go. Rates and timings are made up for the example.
 */
const W = 720;
const H = 250;
const L = 40;
const R = 10;
const T = 12;
const B = 26;
const SPAN = 90; // minutes shown

export default function mount(root: HTMLElement) {
  const svg = $<SVGSVGElement>(".rot-art", root);
  const say = $("[data-say]", root);
  const go = $<HTMLButtonElement>('[data-act="go"]', root);
  const toggleBtn = $<HTMLButtonElement>('[data-toggle="nocompact"]', root);
  let weak = false;
  let pts: [number, number, number][] = []; // minute, used%, pane generation
  let t = 0;
  // A task already under way: the pane starts a third full.
  const START = 38;
  let used = START;
  let gen = 1;
  let phase: "run" | "compact" | "rotate" | "done" = "run";
  let fsm = -1;
  let compacted = false;
  let timer = 0;
  // Ticks to keep an event's message up before the plain usage reading replaces it.
  let hold = 0;
  let rotWait = 0;
  const rate = () => 1.35 + (Math.sin(t / 5) + 1) * 0.35;

  const x = (m: number) => L + (m / SPAN) * (W - L - R);
  const y = (p: number) => T + (1 - p / 100) * (H - T - B);

  function forecast() {
    const eta = (100 - used) / rate();
    return used > 75 && eta < 8 ? "urgent" : used > 70 && eta < 15 ? "warning" : "ok";
  }

  function draw() {
    let out = "";
    for (const p of [0, 25, 50, 75, 100]) out += `<line class="grid" x1="${L}" x2="${W - R}" y1="${y(p)}" y2="${y(p)}"/><text x="${L - 6}" y="${y(p) + 4}" text-anchor="end">${p}%</text>`;
    for (let m = 0; m <= SPAN; m += 15) out += `<text x="${x(m)}" y="${H - 6}" text-anchor="middle">${m}m</text>`;
    out += `<line class="warn-line" x1="${L}" x2="${W - R}" y1="${y(70)}" y2="${y(70)}"/><text class="warn-text" x="${W - R}" y="${y(70) + 15}" text-anchor="end">warning · 70%</text>`;
    out += `<line class="urgent-line" x1="${L}" x2="${W - R}" y1="${y(75)}" y2="${y(75)}"/><text class="urgent-text" x="${W - R}" y="${y(75) - 5}" text-anchor="end">urgent · 75%</text>`;
    for (const g of [1, 2]) {
      const seg = pts.filter((p) => p[2] === g);
      if (seg.length > 1) out += `<path class="use g${g}" d="M${seg.map((p) => `${x(p[0])} ${y(p[1])}`).join("L")}"/>`;
    }
    const last = pts.at(-1);
    if (last) out += `<circle class="dot g${last[2]}" cx="${x(last[0])}" cy="${y(last[1])}" r="4.5"/>`;
    svg.innerHTML = out;
    $$("[data-s]", root).forEach((li, i) => {
      li.className = i < fsm ? "past" : i === fsm ? "now" : "";
    });
  }

  function tick() {
    if (phase === "run") {
      t += 1;
      used = Math.min(99, used + rate());
      pts.push([t, used, gen]);
      const f = forecast();
      if (f === "warning") say.innerHTML = `<b class="warn-text">Warning.</b> ${Math.round(used)}% used, about ${Math.round((100 - used) / rate())} minutes left at this rate.`;
      else if (f === "urgent") {
        if (!compacted) {
          phase = "compact";
          say.innerHTML = `<b class="no-text">Urgent.</b> ${Math.round(used)}% used. NTM sends the agent’s own <code>/compact</code> and waits for a fresh reading.`;
        } else {
          phase = "rotate";
          fsm = 0;
          say.innerHTML = `<b class="no-text">Urgent again</b> after compaction. NTM rotates the pane.`;
        }
      } else if (--hold <= 0) say.innerHTML = `${Math.round(used)}% of the context window used.`;
      if (t >= SPAN - 2) phase = "done";
    } else if (phase === "compact") {
      t += 1;
      const before = used;
      used = weak ? Math.max(68, used - 9) : 31;
      compacted = true;
      hold = 14;
      pts.push([t, used, gen]);
      say.innerHTML = weak
        ? `Compaction freed only ${Math.round(before - used)} points (${Math.round(before)}% → ${Math.round(used)}%). Not enough: the next urgent reading triggers a rotation.`
        : `Compaction verified: usage fell from ${Math.round(before)}% to ${Math.round(used)}%. The conversation continues in the same pane.`;
      phase = "run";
    } else if (phase === "rotate") {
      // Each state holds for a few ticks so it can be read.
      if (fsm > 0 && --rotWait > 0) return draw();
      rotWait = 7;
      fsm++;
      const lines = [
        "",
        "<code>draining</code>: the pane takes no new work and its current turn is allowed to finish.",
        "<code>handing_off</code>: the agent writes a handoff (goal, task, decisions, next steps) and a replacement pane starts.",
        "<code>verifying</code>: the replacement is ready and confirms it has the handoff.",
        "<code>active</code>: the task, the Agent Mail identity and the file reservations move to the replacement, and the old pane is retired.",
      ];
      say.innerHTML = lines[fsm] ?? "";
      if (fsm >= 4) {
        gen = 2;
        used = 9;
        compacted = false;
        t += 1;
        pts.push([t, used, gen]);
        phase = "run";
        fsm = 5;
        hold = 14;
      }
    } else {
      stop();
      say.innerHTML += " End of the example.";
    }
    draw();
  }

  function stop() {
    clearInterval(timer);
    timer = 0;
    go.disabled = false;
  }
  function reset() {
    stop();
    pts = [[0, START, 1]];
    t = 0;
    used = START;
    gen = 1;
    phase = "run";
    fsm = -1;
    compacted = false;
    hold = 0;
    rotWait = 0;
    say.textContent = "Press Run.";
    draw();
  }
  go.addEventListener("click", () => {
    if (phase === "done") reset();
    go.disabled = true;
    timer = window.setInterval(tick, calm ? 600 : 220);
  });
  $<HTMLButtonElement>('[data-act="reset"]', root).addEventListener("click", reset);
  toggleBtn.addEventListener("click", () => {
    weak = toggleBtn.getAttribute("aria-pressed") !== "true";
    toggleBtn.setAttribute("aria-pressed", String(weak));
  });
  reset();
}
