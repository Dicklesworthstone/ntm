/**
 * The engine's own thread: NTM's Go code (engine/wasm, one WebAssembly module: the policy, the pane parser and
 * the demos' functions in engine/api) runs in this dedicated worker. Starting it (Go's runtime and package init, and the first calls) takes a few hundred
 * milliseconds in one go on a slow phone, which on the page's main thread would stall scrolling, animation
 * and input. The page sends { id, fn, args } and gets back { id, result, ms } (ms: how long the Go call took,
 * timed here around it) or { id, error }; once Go is up it gets { ready: true }, or { error } if it could not start.
 *
 * src/build.ts bundles this file on its own, as a classic worker script, with NTM_WASM and NTM_WASM_EXEC defined.
 */

import type { EngineFn } from "./lib";

declare const NTM_WASM: string;
declare const NTM_WASM_EXEC: string;

type Call = { id: number; fn: EngineFn; args: string[] };
const scope = globalThis as unknown as {
  Go: new () => { importObject: WebAssembly.Imports; run(i: WebAssembly.Instance): Promise<void> };
  ntmEngine?: Record<Call["fn"], (...args: string[]) => string>;
  importScripts(...urls: string[]): void;
  postMessage(message: unknown): void;
  addEventListener(type: string, cb: () => void, o?: AddEventListenerOptions): void;
  onmessage: ((e: MessageEvent<Call>) => void) | null;
};

async function start() {
  // The module is asked for first, so its bytes are already coming while wasm_exec.js loads: one round trip less.
  // At low priority, so the scripts and images of what the reader is looking at meanwhile go ahead of its 1.8 MB.
  const res = fetch(NTM_WASM, { priority: "low" });
  scope.importScripts(NTM_WASM_EXEC);
  const go = new scope.Go();
  // engine/wasm/main.go dispatches this on globalThis, which here is the worker.
  const ready = new Promise<void>((ok) => scope.addEventListener("ntm-engine-ready", () => ok(), { once: true }));
  const { instance } =
    "instantiateStreaming" in WebAssembly
      ? await WebAssembly.instantiateStreaming(res, go.importObject).catch(async () =>
          WebAssembly.instantiate(await (await fetch(NTM_WASM)).arrayBuffer(), go.importObject),
        )
      : await WebAssembly.instantiate(await (await res).arrayBuffer(), go.importObject);
  void go.run(instance);
  await ready;
  return scope.ntmEngine!;
}

start().then(
  (engine) => {
    scope.onmessage = ({ data: { id, fn, args } }) => {
      try {
        const t0 = performance.now();
        const result = engine[fn](...args);
        scope.postMessage({ id, result, ms: performance.now() - t0 });
      } catch (err) {
        scope.postMessage({ id, error: String(err) });
      }
    };
    scope.postMessage({ ready: true });
  },
  (err) => scope.postMessage({ error: String(err) }),
);
