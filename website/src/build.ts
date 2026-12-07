import { brotliCompressSync, constants } from "node:zlib";
import { cpSync, existsSync, mkdirSync, readFileSync, readdirSync, rmSync, writeFileSync } from "node:fs";
import { dirname, join, resolve } from "node:path";
import { history, version } from "./data";
import { chapters, home, homeNav } from "./home";
import { origin, shell, type Shell } from "./layout";
import { icon } from "./parts";
import { cardFacts, homeFacts } from "./share";
import { samples as theaterSamples } from "./theater";

const root = resolve(import.meta.dir, "..");
// OUT_DIR lets two builds run side by side without clearing each other's output.
const out = resolve(root, process.env.OUT_DIR ?? "out");
rmSync(out, { recursive: true, force: true });

function emit(path: string, data: string | Uint8Array) {
  const dest = join(out, path);
  mkdirSync(dirname(dest), { recursive: true });
  writeFileSync(dest, data);
}
const hash = (data: string | Uint8Array) => Bun.hash(data).toString(16).padStart(16, "0").slice(0, 10);

/* ---------- The engine: NTM's Go code, compiled to WebAssembly by engine/build.sh ---------- */
const dist = join(root, "engine/dist");
// engine/build.sh also writes the demos' inputs, taken from NTM's repository, to src/generated/demos.json.
for (const f of [join(dist, "ntm.wasm"), join(dist, "wasm_exec.js"), join(root, "src/generated/demos.json")]) {
  if (!existsSync(f)) throw Error(`${f} is missing: run \`bun run engine\` first.`);
}
const wasmBytes = readFileSync(join(dist, "ntm.wasm"));
const wasmPath = `/wasm/ntm.${hash(wasmBytes)}.wasm`;
emit(wasmPath, wasmBytes);
const execBytes = readFileSync(join(dist, "wasm_exec.js"));
const execPath = `/wasm/wasm_exec.${hash(execBytes)}.js`;
emit(execPath, execBytes);
// What a visitor downloads: the module brotli-compressed at the highest setting, stored beside it for worker.js to
// send as is (a quarter smaller than the edge's own on-the-fly zstd or brotli, which matches level 3).
const wasmPacked = brotliCompressSync(wasmBytes, {
  params: { [constants.BROTLI_PARAM_QUALITY]: 11, [constants.BROTLI_PARAM_LGWIN]: 24, [constants.BROTLI_PARAM_SIZE_HINT]: wasmBytes.length },
});
emit(`${wasmPath}.br`, wasmPacked);
const wasmTransfer = wasmPacked.length;

/* ---------- Styles: the shared components, then one file per area ---------- */
const styles = join(root, "src/styles");
const css = [
  readFileSync(join(root, "static/home.css"), "utf8"),
  ...readdirSync(styles)
    .filter((f) => f.endsWith(".css"))
    .sort()
    .map((f) => `/* ---------- ${f} ---------- */\n` + readFileSync(join(styles, f), "utf8")),
].join("\n");
const homeCss = `/home.${hash(css)}.css`;
emit(homeCss, css);

const versions = new Map<string, string>();
/** A static file's address, with its content hash. */
function asset(file: string) {
  if (!versions.has(file)) versions.set(file, `${file}?v=${hash(readFileSync(join(root, "static", file)))}`);
  return versions.get(file)!;
}

/* ---------- Scripts ---------- */
// Every module in src/figures/ draws the figure of the same name, except shared helpers
// (lib.ts and any file whose name starts with an underscore).
const figureDir = join(root, "src/figures");
const figureNames = readdirSync(figureDir)
  .filter((f) => f.endsWith(".ts") && !f.startsWith("_") && f !== "lib.ts" && !f.endsWith(".test.ts"))
  .map((f) => f.slice(0, -3))
  .sort();
const figuresModule = `export const figures = {\n${figureNames
  .map((n) => `  ${JSON.stringify(n)}: () => import(${JSON.stringify(join(figureDir, `${n}.ts`))}),`)
  .join("\n")}\n};\n`;
// The engine runs in its own worker (a classic script, so importScripts can load wasm_exec.js), off the page's main thread.
const engineWorker = await Bun.build({
  entrypoints: [join(figureDir, "_engine-worker.ts")],
  target: "browser",
  format: "iife",
  minify: true,
  naming: { entry: "engine-[hash].[ext]" },
  define: {
    NTM_WASM: JSON.stringify(wasmPath),
    NTM_WASM_EXEC: JSON.stringify(execPath),
  },
});
if (!engineWorker.success) throw new AggregateError(engineWorker.logs, "The engine's worker did not bundle");
const enginePath = `/assets/${engineWorker.outputs[0]!.path.replace(/^\.?\//, "")}`;
emit(enginePath, new Uint8Array(await engineWorker.outputs[0]!.arrayBuffer()));
const bundle = await Bun.build({
  plugins: [
    {
      name: "figures",
      setup(b) {
        b.onResolve({ filter: /^virtual:figures$/ }, () => ({ path: "virtual:figures", namespace: "figures" }));
        b.onLoad({ filter: /.*/, namespace: "figures" }, () => ({ contents: figuresModule, loader: "js" }));
        // The live console's samples and NTM's answers, as src/theater.ts printed them: they travel in the
        // console's own lazily loaded script, not in the page.
        b.onResolve({ filter: /^virtual:theater$/ }, () => ({ path: "virtual:theater", namespace: "theater" }));
        b.onLoad({ filter: /.*/, namespace: "theater" }, () => ({ contents: JSON.stringify(theaterSamples), loader: "json" }));
      },
    },
  ],
  entrypoints: [join(root, "src/client/home.ts")],
  target: "browser",
  format: "esm",
  splitting: true,
  minify: true,
  naming: { entry: "[name]-[hash].[ext]", chunk: "[name]-[hash].[ext]" },
  define: {
    NTM_ENGINE: JSON.stringify(enginePath),
  },
});
if (!bundle.success) throw new AggregateError(bundle.logs, "The figures did not bundle");
let client = "";
for (const file of bundle.outputs) {
  const path = `/assets/${file.path.replace(/^\.?\//, "")}`;
  if (file.kind === "entry-point") client = path;
  emit(path, new Uint8Array(await file.arrayBuffer()));
}

/* ---------- Pages ---------- */
// The overview, and one page per chapter: the same document opened at that chapter, with its own
// title, description and share image (media/share/<id>.jpg and <id>-wide.jpg, from src/stills.ts).
function share(name: string, alt: string): Shell["share"] {
  const file = (n: string) => {
    const path = `/media/share/${n}.jpg`;
    const disk = join(root, path);
    return existsSync(disk) ? `${path}?v=${hash(readFileSync(disk))}` : undefined;
  };
  return { src: file(name) ?? file("home") ?? "/media/share/home.jpg", wide: file(`${name}-wide`) ?? file("home-wide"), alt };
}
const js = `<script>document.documentElement.classList.add("js")</script>`;
const head = `${js}<link rel="stylesheet" href="${homeCss}"><link rel="modulepreload" href="${client}"><script type="module" src="${client}" onerror="document.documentElement.classList.remove('js')"></script>`;
const page = (o: Omit<Shell, "version">) => emit(`${o.path}index.html`, shell({ ...o, version: asset }));
const plain = (s: string) => s.replace(/\*|`/g, "").replace(/\[(.+?)\]\(.+?\)/g, "$1");
const body = home();
const homeAlt = `NTM: Run a swarm of coding agents in tmux. ${homeFacts()
  .map(([v, l]) => `${v} ${l}`)
  .join("; ")}. Beside it, a tmux window of agents at work, and the live console, where NTM’s own Go blocks a hard reset hidden in a command.`;
page({
  path: "/",
  share: share("home", homeAlt),
  title: "NTM · Run a swarm of coding agents in tmux",
  body,
  nav: homeNav,
  head,
});
for (const c of chapters) {
  page({
    path: `/${c.id}/`,
    share: share(c.id, `NTM ${c.number}, ${c.label}: ${plain(c.title)} ${cardFacts(c).map(([v, l]) => `${v} ${plain(l)}`).join("; ")}. Beside it, the chapter’s figure from ntm-tool.com.`),
    title: `${c.label}: ${plain(c.title).replace(/\.$/, "")}`,
    description: c.blurb,
    body,
    nav: homeNav,
    head,
    start: c.id,
  });
}
emit(
  "404.html",
  shell({
    path: "/404/",
    share: share("home", homeAlt),
    title: "Page not found",
    body: `<section class="missing"><div class="wrap"><p class="kick"><span class="joint on" aria-hidden="true"></span>PANE_NOT_FOUND</p><h1 class="d2">No pane <em class="g">at this address</em>.</h1><p class="lede">Nothing is running at this address. Every chapter starts from the overview.</p><pre class="install err"><code>{ "success": false, "error_code": "PANE_NOT_FOUND", "hint": "start from the overview" }</code></pre><div class="cta"><a class="btn go" href="/">Go to the overview${icon("right")}</a></div></div></section>`,
    head: `${js}<link rel="stylesheet" href="${homeCss}">`,
    solid: true,
    version: asset,
  }),
);

/* ---------- Files ---------- */
cpSync(join(root, "static"), out, { recursive: true, filter: (from) => !from.endsWith("home.css") });
if (existsSync(join(root, "media"))) cpSync(join(root, "media"), join(out, "media"), { recursive: true });
for (const [font, pkg, file] of [
  ["inter-latin", "inter", "inter-latin-opsz-normal"],
  ["mono-latin", "jetbrains-mono", "jetbrains-mono-latin-wght-normal"],
] as const) {
  const dir = join(root, "node_modules/@fontsource-variable", pkg);
  emit(`fonts/${font}.woff2`, readFileSync(join(dir, "files", `${file}.woff2`)));
  emit(`fonts/${pkg}-license.txt`, readFileSync(join(dir, "LICENSE")));
}
emit(
  "sitemap.xml",
  `<?xml version="1.0" encoding="UTF-8"?><urlset xmlns="http://www.sitemaps.org/schemas/sitemap/0.9">${["/", ...chapters.map((c) => `/${c.id}/`)]
    .map((p) => `<url><loc>${origin}${p}</loc></url>`)
    .join("")}</urlset>`,
);
emit("robots.txt", `User-agent: *\nAllow: /\nSitemap: ${origin}/sitemap.xml\n`);
emit(
  "_headers",
  ["/assets/*", "/fonts/*", "/wasm/*", "/home.*"].map((p) => `${p}\n  Cache-Control: public, max-age=31536000, immutable\n`).join(""),
);
emit("version.json", JSON.stringify({ ntm: version, commit: history.commit, built: new Date().toISOString() }));
console.log(`Built ${out}: NTM ${version} at ${history.commit}; engine ${wasmPath} (${(wasmBytes.length / 1e6).toFixed(1)} MB, ${(wasmTransfer / 1e6).toFixed(2)} MB compressed); client ${client}.`);
