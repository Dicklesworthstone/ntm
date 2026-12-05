import { $, esc } from "./lib";

/**
 * Reservations, the commit guard and force-release approvals. Guard lines are quoted from
 * internal/cli/guards_check.go and the self-approval error from internal/approval/engine.go.
 */
interface Lease {
  id: number;
  holder: string;
  pane: string;
  pattern: string;
  bead: string;
  left: number;
}
const FILES = ["internal/api/payouts.go", "internal/api/router.go", "internal/store/migrations/0042_payouts.sql", "internal/ledger/post.go", "web/admin/payouts.tsx"];
const AT = "2026-12-04T15:";

const fresh = () => ({
  leases: [
    { id: 41, holder: "BlueLake", pane: "cc_1", pattern: "internal/api/**", bead: "bd-5e2", left: 52 },
    { id: 42, holder: "GreenCastle", pane: "cc_2", pattern: "internal/store/migrations/**", bead: "bd-6f1", left: 38 },
  ] as Lease[],
  approval: "none" as "none" | "pending" | "approved" | "spent",
  elapsed: 0,
});

const glob = (pattern: string, path: string) => path.startsWith(pattern.replace(/\*\*$/, ""));

export default function mount(root: HTMLElement) {
  const tree = $("[data-tree]", root);
  const actions = $("[data-actions]", root);
  const log = $("[data-log]", root);
  let s = fresh();
  let down = false;
  let strict = false;

  const c = (t: string) => `<span class="c">${esc(t)}</span>`;
  const err = (t: string) => `<span class="no-text">${esc(t)}</span>`;
  const ok = (t: string) => `<span class="ok-text">${esc(t)}</span>`;
  const warn = (t: string) => `<span class="warn-text">${esc(t)}</span>`;
  const note = (t: string) => `\n<span class="note">${esc(t)}</span>`;
  const expires = (l: Lease) => `${AT}${String(Math.min(59, 2 + l.left)).padStart(2, "0")}:00Z`;

  function commit(who: string, file: string) {
    const head = `${c(`${who}$ git commit -m "payouts: handlers"`)}\n`;
    if (down) {
      return strict
        ? head + err("[ntm-guard] BLOCKED: Agent Mail reservation check failed and NTM_GUARD_STRICT=1 (fail-closed): connection refused") + "\n" + err("error: commit blocked: Agent Mail unreachable and NTM_GUARD_STRICT=1 requires a completed reservation check") + note("Strict mode fails closed: no reservation check, no commit.")
        : head + warn("[ntm-guard] WARN: Agent Mail unreachable (connection refused) — allowing commit WITHOUT reservation check (degraded mode)") + "\n" + warn("[ntm-guard] WARN: degraded runs are recorded; see 'ntm doctor'. Set NTM_GUARD_STRICT=1 to fail closed.") + note("By default the guard warns and lets the commit through when it cannot ask, and records the degraded run.");
    }
    const holder = s.leases.find((l) => glob(l.pattern, file) && l.holder !== who);
    if (holder)
      return (
        head +
        err(`[ntm-guard] CONFLICT: ${file} is reserved by ${holder.holder} (reservation #${holder.id}, pattern "${holder.pattern}", expires ${expires(holder)})`) +
        "\n" +
        err("[ntm-guard] Resolve with the holder or release the reservation (ntm mail), then retry the commit.") +
        "\n" +
        err("error: commit blocked: 1 staged file(s) conflict with active Agent Mail file reservations") +
        note(`The commit is refused and the holder is named, so ${who} can ask ${holder.holder} instead of overwriting their work.`)
      );
    return head + ok("[ntm-guard] Pre-commit check passed (1 staged file(s), no reservation conflicts)") + note(who === "BlueLake" ? "BlueLake holds this reservation, so its own commit goes through." : "Nobody else holds this path.");
  }

  const ACTIONS: [id: string, label: string, run: () => string][] = [
    ["g-commit", "GreenCastle commits internal/api/payouts.go", () => commit("GreenCastle", FILES[0]!)],
    ["b-commit", "BlueLake commits the same file", () => commit("BlueLake", FILES[0]!)],
    [
      "wait",
      "Forty minutes pass",
      () => {
        s.elapsed += 40;
        const lines: string[] = [];
        for (const l of [...s.leases]) {
          l.left -= 40;
          if (l.id === 42) {
            s.leases = s.leases.filter((x) => x !== l);
            lines.push(ok(`bd-6f1 closed: NTM released reservation #42 (GreenCastle, ${l.pattern}).`));
          } else if (l.left <= 15) {
            l.left = 60;
            lines.push(ok(`Reservation #${l.id} (${l.holder}) was 15 minutes from lapsing while ${l.bead} is still in progress: NTM renewed it for another hour.`));
          }
        }
        return lines.length ? lines.join("\n") + note("The session monitor renews the leases of open tasks and releases them when the task closes.") : note("Nothing to renew yet.");
      },
    ],
    [
      "force",
      "GreenCastle force-releases #41",
      () => {
        const cmd = c(`GreenCastle$ ntm locks force-release payments 41 --note "agent inactive"`) + "\n";
        const lease = s.leases.find((l) => l.id === 41);
        if (!lease) return cmd + err("error: reservation #41 is not active") + note("It was already released.");
        if (s.approval === "approved") {
          s.leases = s.leases.filter((l) => l.id !== 41);
          s.approval = "spent";
          return cmd + ok("Released reservation #41 (BlueLake, internal/api/**). Approval ap-7f3 consumed.") + note("The approval was spent on this one release. Running the command again would need a new one.");
        }
        if (s.approval === "pending") return cmd + warn("Approval ap-7f3 is still pending. Another operator must run: ntm approve ap-7f3") + note("Re-running the command does not bypass the pending request.");
        s.approval = "pending";
        return cmd + warn("Approval required (automation.force_release = approval). Filed request ap-7f3.") + "\n" + warn("Another operator must run: ntm approve ap-7f3") + note("Taking a lease from another agent is approval-gated by default.");
      },
    ],
    [
      "self",
      "GreenCastle approves its own request",
      () => {
        const cmd = c("GreenCastle$ ntm approve ap-7f3") + "\n";
        if (s.approval !== "pending") return cmd + err("error: no pending approval ap-7f3") + note("File a force-release first.");
        return cmd + err("error: SLB violation: approver cannot be the same as requester") + note("NTM compares the OS user, tmux pane, SLB session and agent name, so an agent cannot approve its own request from another shell.");
      },
    ],
    [
      "you",
      "You approve it",
      () => {
        const cmd = c("you$ ntm approve ap-7f3") + "\n";
        if (s.approval !== "pending") return cmd + err("error: no pending approval ap-7f3") + note(s.approval === "spent" ? "That approval was already used." : "File a force-release first.");
        s.approval = "approved";
        return cmd + ok("Approved ap-7f3: force_release of reservation #41 in payments.") + note("Now re-run the force-release. It executes exactly once.");
      },
    ],
    [
      "reset",
      "Start over",
      () => {
        s = fresh();
        return note("Two reservations: BlueLake has internal/api/** for bd-5e2, GreenCastle has internal/store/migrations/** for bd-6f1.");
      },
    ],
  ];

  function drawTree() {
    tree.innerHTML = FILES.map((f) => {
      const l = s.leases.find((x) => glob(x.pattern, f));
      return `<li class="${l ? "held" : "free"}"${l ? ` style="--agent:${l.holder === "BlueLake" ? "#cba6f7" : "#89dceb"}"` : ""}><code>${esc(f)}</code>${l ? `<span class="hold"><b>${l.holder}</b> #${l.id} · ${l.left}m left</span>` : '<span class="hold free">free</span>'}</li>`;
    }).join("");
  }

  actions.innerHTML = ACTIONS.map(([id, label]) => `<button type="button" class="preset${id === "reset" ? " ghost" : ""}" data-a="${id}">${esc(label)}</button>`).join("");
  actions.addEventListener("click", (e) => {
    const b = (e.target as Element).closest<HTMLButtonElement>("[data-a]");
    if (!b) return;
    const a = ACTIONS.find(([id]) => id === b.dataset.a)!;
    log.innerHTML = a[2]().replace(/^\n/, "");
    drawTree();
  });
  for (const [name, set] of [
    ["down", (v: boolean) => (down = v)],
    ["strict", (v: boolean) => (strict = v)],
  ] as const) {
    const b = root.querySelector<HTMLButtonElement>(`[data-toggle="${name}"]`)!;
    b.addEventListener("click", () => {
      const v = b.getAttribute("aria-pressed") !== "true";
      b.setAttribute("aria-pressed", String(v));
      set(v);
    });
  }
  drawTree();
  log.innerHTML = note("Two reservations: BlueLake has internal/api/** for bd-5e2, GreenCastle has internal/store/migrations/** for bd-6f1. Pick what happens next.").trimStart();
}
