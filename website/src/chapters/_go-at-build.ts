/**
 * NTM's Go code at build time, for the Spawn, Watch, Send and Assign chapters: the same WebAssembly module the
 * page runs in its worker (engine/dist/ntm.wasm, built by engine/build.sh), started once in Bun while the site is
 * built. A figure prints the answers it computes here, so the page opens on NTM's own verdicts before the browser
 * has started the engine, and the browser's answers to the same inputs can be checked against them.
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

/** One of the engine's demo functions, answered by NTM's Go now; throws the engine's message when it refuses the input. */
export function go<F extends DemoFn>(fn: F, input: DemoCalls[F][0]): DemoCalls[F][1] {
  const out = JSON.parse(fns[fn]!(JSON.stringify(input))) as DemoCalls[F][1] & { error?: string };
  if (out && typeof out === "object" && Object.keys(out).length === 1 && typeof out.error === "string") throw Error(`${fn}: ${out.error}`);
  return out;
}

/** internal/agent's reading of a capture, as engine/wasm parse returns it. */
export const parseAtBuild = (capture: string, hint: string) => JSON.parse(fns.parse!(capture, hint)) as Record<string, unknown>;
