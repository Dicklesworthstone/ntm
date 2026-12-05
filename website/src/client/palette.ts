/** The search palette: chapters, sections, agent CLIs, robot commands, reasoning modes and tools. */

interface Entry {
  k: string;
  t: string;
  d?: string;
  h: string;
  q?: string;
  m?: string;
}

const esc = (s: string) => s.replaceAll("&", "&amp;").replaceAll("<", "&lt;").replaceAll(">", "&gt;");

export function palette() {
  const dialog = document.querySelector<HTMLDialogElement>("dialog.pal");
  const data = document.getElementById("ntm-search");
  if (!dialog || !data) return;
  const index: Entry[] = JSON.parse(data.textContent ?? "[]");
  const hay = index.map((e) => [e.t.toLowerCase(), (e.d ?? "").toLowerCase(), e.k.toLowerCase()] as const);
  const q = dialog.querySelector<HTMLInputElement>("[data-pal-q]")!;
  const list = dialog.querySelector<HTMLUListElement>("[data-pal-list]")!;
  const count = dialog.querySelector<HTMLElement>("[data-pal-count]")!;
  let shown: Entry[] = [];
  let at = 0;

  const score = (i: number, terms: string[]) => {
    const [t, d, k] = hay[i]!;
    let s = 0;
    for (const term of terms) {
      if (t.startsWith(term) || t.includes(`-${term}`) || t.includes(` ${term}`)) s += 6;
      else if (t.includes(term)) s += 4;
      else if (k.includes(term)) s += 2;
      else if (d.includes(term)) s += 1;
      else return 0;
    }
    return s;
  };

  function render() {
    const terms = q.value.trim().toLowerCase().split(/\s+/).filter(Boolean);
    shown = terms.length
      ? index
          .map((e, i) => [e, score(i, terms)] as const)
          .filter(([, s]) => s > 0)
          .sort((a, b) => b[1] - a[1])
          .slice(0, 40)
          .map(([e]) => e)
      : index.filter((e) => e.k.endsWith("Chapter") || e.k === "Overview");
    at = 0;
    list.innerHTML = shown.length
      ? shown
          .map(
            (e, i) =>
              `<li role="option" id="pal-${i}" aria-selected="${i === 0}" data-i="${i}"><span class="pal-k">${esc(e.k)}</span><b>${esc(e.t)}</b>${e.d ? `<span class="pal-d">${esc(e.d)}</span>` : ""}</li>`,
          )
          .join("")
      : `<li class="pal-none">Nothing matches “${esc(q.value.trim())}”.</li>`;
    count.textContent = terms.length ? `${shown.length}${shown.length === 40 ? "+" : ""} results` : `${index.length} things to find`;
    q.setAttribute("aria-activedescendant", shown.length ? "pal-0" : "");
  }

  function move(to: number) {
    if (!shown.length) return;
    at = (to + shown.length) % shown.length;
    for (const li of list.querySelectorAll<HTMLElement>("[data-i]")) li.setAttribute("aria-selected", String(Number(li.dataset.i) === at));
    const li = list.querySelector<HTMLElement>(`[data-i="${at}"]`);
    li?.scrollIntoView({ block: "nearest" });
    q.setAttribute("aria-activedescendant", `pal-${at}`);
  }

  /** Waits for a figure to mount, then hands it the query. */
  function arrive(e: Entry) {
    if (!e.q && !e.m) return;
    const fig = document.getElementById(e.q ? "fig-robot" : "fig-modes");
    let tries = 0;
    const go = () => {
      if (!fig?.hasAttribute("data-ready")) {
        if (++tries < 40) setTimeout(go, 100);
        return;
      }
      if (e.q) {
        const input = fig.querySelector<HTMLInputElement>("[data-q]");
        const all = fig.querySelector<HTMLButtonElement>('[data-cat=""]');
        all?.click();
        if (input) {
          input.value = e.q;
          input.dispatchEvent(new Event("input", { bubbles: true }));
          fig.querySelector<HTMLElement>(".ex-list [data-n]")?.click();
        }
      } else if (e.m) {
        const b = fig.querySelector<HTMLButtonElement>(`.mode[data-id="${CSS.escape(e.m)}"]`);
        b?.focus();
        b?.click();
      }
    };
    go();
  }

  function open(i: number) {
    const e = shown[i];
    if (!e) return;
    dialog!.close();
    const target = document.querySelector(e.h);
    if (target) {
      history.pushState(null, "", e.h);
      target.scrollIntoView({ block: "start" });
    } else location.hash = e.h;
    arrive(e);
  }

  function show() {
    if (dialog!.open) return;
    q.value = "";
    render();
    dialog!.showModal();
    q.focus();
  }

  q.addEventListener("input", render);
  q.addEventListener("keydown", (ev) => {
    if (ev.key === "ArrowDown") {
      ev.preventDefault();
      move(at + 1);
    } else if (ev.key === "ArrowUp") {
      ev.preventDefault();
      move(at - 1);
    } else if (ev.key === "Enter") {
      ev.preventDefault();
      open(at);
    } else if (ev.key === "Escape") {
      // A search field would spend Esc on clearing itself; here it closes the palette.
      ev.preventDefault();
      dialog.close();
    }
  });
  list.addEventListener("click", (ev) => {
    const li = (ev.target as Element).closest<HTMLElement>("[data-i]");
    if (li) open(Number(li.dataset.i));
  });
  list.addEventListener("mousemove", (ev) => {
    const li = (ev.target as Element).closest<HTMLElement>("[data-i]");
    if (li && Number(li.dataset.i) !== at) move(Number(li.dataset.i));
  });
  // A click on the backdrop closes it.
  dialog.addEventListener("click", (ev) => {
    if (ev.target === dialog) dialog.close();
  });
  for (const b of document.querySelectorAll<HTMLElement>("[data-search]")) b.addEventListener("click", show);
  addEventListener("keydown", (ev) => {
    const t = ev.target as HTMLElement;
    const typing = t.closest("input, textarea, select, [contenteditable=true]");
    if ((ev.key === "k" && (ev.metaKey || ev.ctrlKey)) || (ev.key === "/" && !typing && !ev.metaKey && !ev.ctrlKey && !ev.altKey)) {
      ev.preventDefault();
      show();
    }
  });
}
