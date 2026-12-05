import { $, embedded, engine, engineStatus, esc } from "./lib";

interface Reading {
  file: string;
  hint: string;
  type: string;
  working: boolean;
  idle: boolean;
  rate_limited: boolean;
  error: boolean;
  confidence: number;
  recommendation: string;
  context_remaining?: number;
  work_indicators?: string[];
  limit_indicators?: string[];
}

import { RECOMMEND } from "./_recommend";

const state = (r: Reading): [string, string] =>
  r.rate_limited ? ["limited", "Rate limited"] : r.error ? ["error", "Error"] : r.working ? ["working", "Working"] : r.idle ? ["idle", "Idle"] : ["unknown", "Unknown"];

export default function mount(root: HTMLElement) {
  const readings = embedded<Reading[]>(root, "readings");
  const captures = embedded<string[]>(root, "captures");
  const select = $<HTMLSelectElement>("[data-fixture]", root);
  const area = $<HTMLTextAreaElement>("[data-capture]", root);
  const file = $("[data-file]", root);
  const status = engineStatus($("[data-engine]", root), "internal/agent");
  let current = 0;
  let live: ((capture: string, hint: string) => Reading) | undefined;

  function show(r: Reading) {
    const [cls, label] = state(r);
    const big = $("[data-state]", root);
    big.className = `state-big s-${cls}`;
    big.textContent = label;
    $("[data-rec]", root).textContent = r.recommendation;
    $("[data-rec-text]", root).textContent = RECOMMEND[r.recommendation] ?? "";
    $("[data-conf]", root).textContent = r.confidence.toFixed(2);
    $("[data-conf-bar]", root).style.width = `${Math.round(r.confidence * 100)}%`;
    $("[data-type]", root).textContent = r.type;
    $("[data-ctx]", root).textContent = r.context_remaining !== undefined ? `${Math.round(r.context_remaining)}%` : "not shown on screen";
    const ev = [...(r.work_indicators ?? []), ...(r.limit_indicators ?? [])];
    $("[data-evidence]", root).innerHTML = ev.length ? ev.map((e) => `<code>${esc(e)}</code>`).join(" ") : "none matched";
  }

  function pick(i: number) {
    current = i;
    area.value = captures[i]!;
    file.textContent = readings[i]!.file;
    if (live) show(live(area.value, readings[i]!.hint));
    else show(readings[i]!);
  }
  select.addEventListener("change", () => pick(Number(select.value)));

  let queued = 0;
  area.addEventListener("input", () => {
    if (!live) return;
    cancelAnimationFrame(queued);
    queued = requestAnimationFrame(() => show(live!(area.value, readings[current]!.hint)));
  });

  engine()
    .then((e) => {
      live = (capture, hint) => JSON.parse(e.parse(capture, hint)) as Reading;
      status.ok();
      root.dataset.live = "";
      show(live(area.value, readings[current]!.hint));
    })
    .catch((err) => {
      console.error(err);
      status.fail();
      area.readOnly = true;
    });
}
