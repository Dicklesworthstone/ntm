import { $, $$, embedded, esc, put } from "./lib";

type Param = readonly [flag: string, type: string, required: number, description: string];
export interface Cmd {
  n: string;
  f: string;
  c: string;
  s: string;
  p: Param[];
  e: string[];
  id: string;
}

/** One command's card: its area, schema, flag, summary, parameters and examples. The build prints the first one shown. */
export function detailHtml(c: Cmd, cats: Record<string, string>) {
  const params = c.p.length
    ? `<table class="data params"><thead><tr><th scope="col">Flag</th><th scope="col">Type</th><th scope="col">What it does</th></tr></thead><tbody>${c.p
        .map(([f, t, r, d]) => `<tr><td><code>${esc(f)}</code>${r ? ' <span class="req">required</span>' : ""}</td><td>${esc(t)}</td><td>${esc(d)}</td></tr>`)
        .join("")}</tbody></table>`
    : `<p class="muted">No parameters.</p>`;
  return `<p class="micro">${esc(cats[c.c] ?? c.c)}${c.id ? ` · <code>${esc(c.id)}</code>` : ""}</p><h4><code>${esc(c.f)}</code></h4><p class="sum">${esc(c.s)}</p>${params}${c.e.length ? `<p class="micro">Examples</p><pre class="well">${c.e.map((x) => esc(x)).join("\n")}</pre>` : ""}`;
}
/** The command the figure opens on. */
export const opening = (cmds: Cmd[]) => cmds.find((c) => c.n === "send") ?? cmds[0]!;

export default function mount(root: HTMLElement) {
  const cmds = embedded<Cmd[]>(root, "commands");
  const cats = embedded<Record<string, string>>(root, "cats");
  const q = $<HTMLInputElement>("[data-q]", root);
  const list = $("[data-list]", root);
  const detail = $("[data-detail]", root);
  const count = $("[data-count]", root);
  let cat = "";
  let selected = opening(cmds);
  let shown: Cmd[] = [];

  function show(c: Cmd) {
    selected = c;
    for (const b of $$("[data-n]", list)) {
      if (b.dataset.n === c.n) b.setAttribute("aria-current", "true");
      else b.removeAttribute("aria-current");
    }
    detail.innerHTML = detailHtml(c, cats);
  }

  function filter() {
    const term = q.value.trim().toLowerCase();
    shown = cmds.filter((c) => (!cat || c.c === cat) && (!term || c.n.includes(term) || c.f.includes(term) || c.s.toLowerCase().includes(term)));
    count.textContent = `${shown.length} of ${cmds.length} commands`;
    list.innerHTML = shown.length
      ? shown
          .map((c) => `<li><button type="button" data-n="${esc(c.n)}"${c === selected ? ' aria-current="true"' : ""}><code>${esc(c.f)}</code><span>${esc(c.s)}</span></button></li>`)
          .join("")
      : `<li class="none">Nothing matches. Try a shorter word.</li>`;
    if (shown.length && !shown.includes(selected)) show(shown[0]!);
  }

  list.addEventListener("click", (e) => {
    const b = (e.target as Element).closest<HTMLElement>("[data-n]");
    if (b) show(cmds.find((c) => c.n === b.dataset.n)!);
  });
  // Up and down arrows move between commands as well as Tab does.
  list.addEventListener("keydown", (e) => {
    if (e.key !== "ArrowDown" && e.key !== "ArrowUp") return;
    const buttons = $$<HTMLButtonElement>("[data-n]", list);
    const i = buttons.indexOf(document.activeElement as HTMLButtonElement);
    if (i < 0) return;
    e.preventDefault();
    const next = buttons[Math.max(0, Math.min(buttons.length - 1, i + (e.key === "ArrowDown" ? 1 : -1)))]!;
    next.focus();
    show(cmds.find((c) => c.n === next.dataset.n)!);
  });
  q.addEventListener("input", filter);
  // The contract: each exit code shows the envelope that comes with it.
  const envs = embedded<Record<string, string>>(root, "envelopes");
  const env = $("[data-env]", root);
  for (const b of $$<HTMLButtonElement>("[data-code]", root))
    b.addEventListener("click", () => {
      for (const o of $$("[data-code]", root)) o.setAttribute("aria-pressed", String(o === b));
      env.innerHTML = envs[b.dataset.code!]!;
      env.dataset.code = b.dataset.code;
    });
  root.addEventListener("click", (e) => {
    const chip = (e.target as Element).closest<HTMLButtonElement>("[data-cat]");
    if (!chip) return;
    cat = chip.dataset.cat!;
    for (const b of $$("[data-cat]", root)) b.setAttribute("aria-pressed", String(b === chip));
    filter();
  });
  filter();
  // filter() marked the selected command in the list, and the build printed its card: write the card only if it differs.
  put(detail, detailHtml(selected, cats));
}
