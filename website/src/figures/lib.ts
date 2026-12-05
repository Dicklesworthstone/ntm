/** Helpers the figures share. */

declare const NTM_ENGINE: string;
declare const NTM_WASM_BYTES: number;

export const calm = typeof matchMedia !== "undefined" && matchMedia("(prefers-reduced-motion: reduce)").matches;

export const $ = <T extends Element = HTMLElement>(sel: string, root: ParentNode = document) => root.querySelector<T>(sel)!;
export const $$ = <T extends Element = HTMLElement>(sel: string, root: ParentNode = document) => [...root.querySelectorAll<T>(sel)];

export const esc = (s: string) => s.replaceAll("&", "&amp;").replaceAll("<", "&lt;").replaceAll(">", "&gt;").replaceAll('"', "&quot;");

/** Data the build embedded beside the figure. */
export function embedded<T>(root: ParentNode, name: string): T {
  const el = root.querySelector(`script[data-embed="${name}"]`);
  if (!el) throw Error(`missing embedded data ${name}`);
  return JSON.parse(el.textContent!);
}

/** Calls back with true when the element is on screen and false when it leaves. */
export function onVisible(el: Element, cb: (visible: boolean) => void) {
  const io = new IntersectionObserver((entries) => {
    for (const e of entries) cb(e.isIntersecting);
  });
  io.observe(el);
  return () => io.disconnect();
}

/** A segmented control: calls back with the chosen value, and can be set from code. */
export function segmented(root: ParentNode, name: string, cb: (v: string) => void) {
  const seg = root.querySelector<HTMLElement>(`[data-seg="${name}"]`)!;
  const set = (v: string, fire = true) => {
    for (const b of seg.querySelectorAll<HTMLButtonElement>("button")) b.setAttribute("aria-pressed", String(b.dataset.v === v));
    if (fire) cb(v);
  };
  seg.addEventListener("click", (e) => {
    const b = (e.target as Element).closest<HTMLButtonElement>("button");
    if (b) set(b.dataset.v!);
  });
  return set;
}

/** A slider: keeps its filled track and readout in step and calls back with the value. */
export function slider(root: ParentNode, name: string, show: (v: number) => string, cb: (v: number) => void) {
  const label = root.querySelector<HTMLElement>(`[data-range="${name}"]`)!;
  const input = label.querySelector("input")!;
  const out = label.querySelector("output")!;
  const update = () => {
    const v = Number(input.value);
    const p = ((v - Number(input.min)) / (Number(input.max) - Number(input.min))) * 100;
    input.style.setProperty("--p", `${p}%`);
    out.textContent = show(v);
    cb(v);
  };
  input.addEventListener("input", update);
  return { input, update, value: () => Number(input.value) };
}

export function toggled(root: ParentNode, name: string, cb: (on: boolean) => void) {
  const b = root.querySelector<HTMLButtonElement>(`[data-toggle="${name}"]`)!;
  b.addEventListener("click", () => {
    const on = b.getAttribute("aria-pressed") !== "true";
    b.setAttribute("aria-pressed", String(on));
    cb(on);
  });
  return (on: boolean) => b.setAttribute("aria-pressed", String(on));
}

/* ---------- NTM's Go code, compiled to WebAssembly ---------- */

/** Each call returns the JSON string engine/wasm/main.go returns, once the engine's worker has answered. */
export interface Engine {
  check(command: string): Promise<string>;
  parse(capture: string, hint: string): Promise<string>;
}
let loading: Promise<Engine> | undefined;

/**
 * Loads internal/policy and internal/agent, compiled to WebAssembly (one module for both), in a worker
 * (_engine-worker.ts): starting Go takes a few hundred milliseconds in one go, which on this thread would
 * stall scrolling and input. Fails where workers or WebAssembly are missing.
 */
export function engine(): Promise<Engine> {
  loading ??= new Promise((ok, fail) => {
    const worker = new Worker(NTM_ENGINE);
    const waiting = new Map<number, { ok: (json: string) => void; fail: (err: Error) => void }>();
    let next = 0;
    const call = (fn: keyof Engine, args: string[]) =>
      new Promise<string>((ok, fail) => {
        waiting.set(++next, { ok, fail });
        worker.postMessage({ id: next, fn, args });
      });
    worker.onmessage = ({ data }: MessageEvent<{ id?: number; ready?: true; result?: string; error?: string }>) => {
      const p = data.id === undefined ? undefined : waiting.get(data.id);
      if (p) {
        waiting.delete(data.id!);
        if (data.error === undefined) p.ok(data.result!);
        else p.fail(Error(data.error));
      } else if (data.ready) ok({ check: (command) => call("check", [command]), parse: (capture, hint) => call("parse", [capture, hint]) });
      else fail(Error(data.error));
    };
    worker.onerror = (e) => {
      const err = Error(e.message || "the engine's worker did not start");
      fail(err);
      for (const p of waiting.values()) p.fail(err);
      waiting.clear();
    };
  });
  return loading;
}

/** Shows only the answer to the newest question: an answer that arrives after a newer question was asked is dropped. */
export function latest<A extends unknown[], R>(ask: (...args: A) => Promise<R>, show: (answer: R) => void) {
  let asked = 0;
  return (...args: A) => {
    const n = ++asked;
    ask(...args).then((answer) => n === asked && show(answer), console.error);
  };
}
export const engineSize = () => `${(NTM_WASM_BYTES / 1e6).toFixed(1)} MB`;

/** A small status line for figures that run the engine. */
export function engineStatus(el: HTMLElement, what: string) {
  el.dataset.state = "loading";
  el.textContent = `Loading ${what} (${engineSize()} of WebAssembly)…`;
  return {
    ok: () => {
      el.dataset.state = "ok";
      el.textContent = `${what} · running in this tab, compiled from Go to WebAssembly`;
    },
    fail: () => {
      el.dataset.state = "fail";
      el.textContent = `${what} did not load in this browser; the verdicts shown were computed by the same code when this page was built.`;
    },
  };
}

/** Copies text and says so on the button. */
export async function copyText(button: HTMLElement, text: string) {
  try {
    await navigator.clipboard.writeText(text);
    button.dataset.done = "";
    const label = button.querySelector("span");
    const was = label?.textContent;
    if (label) label.textContent = "Copied";
    setTimeout(() => {
      delete button.dataset.done;
      if (label && was) label.textContent = was;
    }, 1600);
  } catch {
    /* Clipboard refused (insecure context or permissions); the text stays selectable. */
  }
}
