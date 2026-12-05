/** Checks the built site: every in-page anchor and local file it links to exists, and no id repeats. */
import { existsSync, readFileSync, readdirSync, statSync } from "node:fs";
import { join, resolve } from "node:path";

const out = resolve(import.meta.dir, "..", process.env.OUT_DIR ?? "out");
const problems: string[] = [];
const pages: string[] = [];
(function walk(dir: string) {
  for (const f of readdirSync(dir)) {
    const p = join(dir, f);
    if (statSync(p).isDirectory()) walk(p);
    else if (f.endsWith(".html")) pages.push(p);
  }
})(out);

for (const page of pages) {
  const html = readFileSync(page, "utf8");
  const rel = page.slice(out.length);
  const ids = [...html.matchAll(/\sid="([^"]+)"/g)].map((m) => m[1]!);
  const seen = new Set<string>();
  for (const id of ids) {
    if (seen.has(id)) problems.push(`${rel}: duplicate id "${id}"`);
    seen.add(id);
  }
  for (const m of html.matchAll(/\shref="#([^"]+)"/g)) if (!seen.has(m[1]!)) problems.push(`${rel}: #${m[1]} has no target`);
  for (const m of html.matchAll(/\s(?:href|src)="(\/[^"#?]*)/g)) {
    const path = m[1]!;
    const file = path.endsWith("/") ? join(out, path, "index.html") : join(out, path);
    if (path.startsWith("/#")) continue;
    if (!existsSync(file)) problems.push(`${rel}: ${path} does not exist`);
  }
  for (const m of html.matchAll(/\shref="\/#([^"]+)"/g)) {
    const home = readFileSync(join(out, "index.html"), "utf8");
    if (!home.includes(`id="${m[1]}"`)) problems.push(`${rel}: /#${m[1]} has no target on the home page`);
  }
}
if (problems.length) {
  console.error(problems.join("\n"));
  process.exit(1);
}
console.log(`Checked ${pages.length} pages: anchors, local links and ids are sound.`);
