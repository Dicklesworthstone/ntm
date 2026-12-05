/** Serves out/ locally the way the Worker does: index.html for directories, 404.html otherwise, wasm typed. */
import { existsSync, statSync } from "node:fs";
import { join, resolve } from "node:path";

const out = resolve(import.meta.dir, "..", process.env.OUT_DIR ?? "out");
const port = Number(process.env.PORT ?? 4321);
Bun.serve({
  port,
  fetch(req) {
    let path = decodeURIComponent(new URL(req.url).pathname);
    let file = join(out, path);
    if (existsSync(file) && statSync(file).isDirectory()) file = join(file, "index.html");
    if (!existsSync(file)) return new Response(Bun.file(join(out, "404.html")), { status: 404, headers: { "Content-Type": "text/html; charset=utf-8" } });
    const headers: Record<string, string> = { "Cache-Control": "no-store" };
    if (file.endsWith(".wasm")) headers["Content-Type"] = "application/wasm";
    return new Response(Bun.file(file), { headers });
  },
});
console.log(`http://localhost:${port}/`);
