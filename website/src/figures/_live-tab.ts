/**
 * Links from a chapter figure to the live console under the hero (#live): following one opens the named tab
 * (data-live-tab="assign", "locks", "pane"…) once the console has mounted. Without scripts the link still lands on #live.
 */
export function liveTabLinks(root: HTMLElement) {
  for (const a of root.querySelectorAll<HTMLAnchorElement>("a[data-live-tab]")) {
    a.addEventListener("click", () => {
      const open = () => document.getElementById(`th-tab-${a.dataset.liveTab}`)?.click();
      const th = document.getElementById("fig-theater");
      if (!th || th.hasAttribute("data-ready")) return void setTimeout(open, 60);
      const mo = new MutationObserver(() => {
        if (!th.hasAttribute("data-ready")) return;
        mo.disconnect();
        open();
      });
      mo.observe(th, { attributes: true, attributeFilter: ["data-ready"] });
    });
  }
}
