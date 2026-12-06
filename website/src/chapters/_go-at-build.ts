/**
 * NTM's Go code at build time, for every answer the site prints before the browser's engine is up: the live
 * console under the hero (src/theater.ts) and every chapter figure that runs NTM. It is the WebAssembly module
 * the page runs in its worker (engine/dist/ntm.wasm, built by engine/build.sh), started once in Bun while the
 * site is built, so an answer printed at build and the answer the browser computes come from the same binary,
 * and each figure builds its inputs with the same TypeScript in both places.
 *
 * Build-time only: it reads files from disk, so no figure module may import it.
 */
import { readFileSync } from "node:fs";
import { resolve } from "node:path";
import type { DemoCalls, DemoFn } from "../figures/lib";

const dist = resolve(import.meta.dir, "../../engine/dist");
const g = globalThis as unknown as {
  Go: new () => { importObject: WebAssembly.Imports; run(i: WebAssembly.Instance): Promise<void> };
  ntmEngine?: Record<string, (...args: string[]) => string>;
  addEventListener(type: string, cb: () => void, o?: AddEventListenerOptions): void;
};

async function start() {
  // wasm_exec.js is Go's own loader, copied from the Go toolchain by engine/build.sh; importing it for its side
  // effect defines globalThis.Go.
  if (!g.Go) await import(resolve(dist, "wasm_exec.js"));
  const go = new g.Go();
  // engine/wasm/main.go announces itself with this event once its functions are on globalThis.ntmEngine.
  const ready = new Promise<void>((ok) => g.addEventListener("ntm-engine-ready", () => ok(), { once: true }));
  const { instance } = await WebAssembly.instantiate(readFileSync(resolve(dist, "ntm.wasm")), go.importObject);
  void go.run(instance);
  await ready;
  return g.ntmEngine!;
}

const fns = g.ntmEngine ?? (await start());

/** An answer, or the engine's message when it refused the input ({"error": "…"} and nothing else). */
function answer<T>(fn: string, json: string): T {
  const out = JSON.parse(json) as T & { error?: string };
  if (out && typeof out === "object" && Object.keys(out).length === 1 && typeof out.error === "string") throw Error(`${fn}: ${out.error}`);
  return out;
}

/** One of the engine's demo functions, answered by NTM's Go now; throws the engine's message when it refuses the input. */
export const go = <F extends DemoFn>(fn: F, input: DemoCalls[F][0]): DemoCalls[F][1] => answer(fn, fns[fn]!(JSON.stringify(input)));

/** internal/agent's reading of a capture, as the engine's parse returns it. */
export const parseAtBuild = <T>(capture: string, hint: string) => answer<T>("parse", fns.parse!(capture, hint));

/** internal/policy's verdict on a command, as the engine's check returns it. */
export const checkAtBuild = <T>(command: string) => answer<T>("check", fns.check!(command));

/** Fails the build when a sample no longer shows what the page says about it. */
export function must(ok: unknown, message: string): asserts ok {
  if (!ok) throw Error(`build: ${message}`);
}
