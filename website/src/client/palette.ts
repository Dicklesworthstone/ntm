/** The search palette: chapters, sections, agent CLIs, robot commands, reasoning modes and tools. */

interface Entry {
  k: string;
  t: string;
  d?: string;
  h: string;
  q?: string;
  m?: string;
}

/** The most results drawn at once; the count says how many more there are. */
const LIMIT = 40;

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
    const hits = terms.length
      ? index
          .map((e, i) => [e, score(i, terms)] as const)
          .filter(([, s]) => s > 0)
          .sort((a, b) => b[1] - a[1])
          .map(([e]) => e)
      : index.filter((e) => e.k.endsWith("Chapter") || e.k === "Overview");
    shown = hits.slice(0, LIMIT);
    at = 0;
    list.innerHTML = shown.length
      ? shown
          .map(
            (e, i) =>
              `<li role="option" id="pal-${i}" aria-selected="${i === 0}" data-i="${i}"><span class="pal-k">${esc(e.k)}</span><b>${esc(e.t)}</b>${e.d ? `<span class="pal-d">${esc(e.d)}</span>` : ""}</li>`,
          )
          .join("")
      : `<li class="pal-none" role="option" aria-disabled="true" aria-selected="false">Nothing matches “${esc(q.value.trim())}”.</li>`;
    count.textContent = !terms.length
      ? `${index.length} things to find`
      : hits.length > shown.length
        ? `${shown.length} of ${hits.length} results`
        : `${hits.length} result${hits.length === 1 ? "" : "s"}`;
    if (shown.length) q.setAttribute("aria-activedescendant", "pal-0");
    else q.removeAttribute("aria-activedescendant");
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
        // The figure mounts once it nears the viewport; give a long smooth scroll time to get there.
        if (++tries < 80) setTimeout(go, 100);
        return;
      }
      if (e.q) {
        const input = fig.querySelector<HTMLInputElement>("[data-q]");
        fig.querySelector<HTMLButtonElement>('[data-cat=""]')?.click();
        if (input) {
          input.value = e.q;
          input.dispatchEvent(new Event("input", { bubbles: true }));
          // The filter matches substrings, so pick the command whose flag is the one asked for.
          const buttons = [...fig.querySelectorAll<HTMLButtonElement>(".ex-list [data-n]")];
          const exact = buttons.find((b) => b.querySelector("code")?.textContent === e.q) ?? buttons[0];
          exact?.click();
          exact?.focus({ preventScroll: true });
        }
      } else if (e.m) {
        const b = fig.querySelector<HTMLButtonElement>(`.mode[data-id="${CSS.escape(e.m)}"]`);
        b?.focus({ preventScroll: true });
        b?.click();
      }
    };
    go();
  }

  function open(i: number) {
    const e = shown[i];
    if (!e) return;
    dialog!.close();
    const target = document.querySelector<HTMLElement>(e.h);
    if (target) {
      history.pushState(null, "", e.h);
      // A jump, not a glide: a smooth scroll would wake every figure it passes, and their drawing
      // would move the target while the scroll is still heading for its old position.
      target.scrollIntoView({ block: "start", behavior: "instant" });
      // Keyboard and screen-reader users continue from where they landed, not from the search button.
      if (!target.hasAttribute("tabindex")) target.setAttribute("tabindex", "-1");
      target.focus({ preventScroll: true });
    } else location.hash = e.h;
    arrive(e);
  }

  // The full placeholder is cut off on a phone; a short one reads whole.
  const long = q.placeholder;
  function show() {
    if (dialog!.open) return;
    q.placeholder = matchMedia("(max-width: 599px)").matches ? "Search the site…" : long;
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
  // Only a pointer that really moved changes the selection; scrolling the list under a resting
  // pointer must not take it away from the keyboard.
  let px = -1;
  let py = -1;
  list.addEventListener("mousemove", (ev) => {
    if (ev.clientX === px && ev.clientY === py) return;
    px = ev.clientX;
    py = ev.clientY;
    const li = (ev.target as Element).closest<HTMLElement>("[data-i]");
    if (li && Number(li.dataset.i) !== at) move(Number(li.dataset.i));
  });
  dialog.querySelector("[data-pal-close]")?.addEventListener("click", () => dialog.close());
  // A click on the backdrop closes it.
  dialog.addEventListener("click", (ev) => {
    if (ev.target === dialog) dialog.close();
  });
  for (const b of document.querySelectorAll<HTMLElement>("[data-search]")) b.addEventListener("click", show);
  window.addEventListener("keydown", (ev) => {
    const t = ev.target;
    const typing = t instanceof Element && t.closest("input, textarea, select, [contenteditable]:not([contenteditable=false])");
    if ((ev.key === "k" && (ev.metaKey || ev.ctrlKey)) || (ev.key === "/" && !typing && !ev.metaKey && !ev.ctrlKey && !ev.altKey)) {
      ev.preventDefault();
      show();
    }
  });
}
