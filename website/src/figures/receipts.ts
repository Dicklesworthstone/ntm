import { $, esc, put, putText } from "./lib";

/**
 * --op-id semantics from internal/robot/operation_idempotency.go: the first call claims the
 * operation before any pane is touched; an identical retry replays the recorded outcome; the
 * same id with a different request is IDEMPOTENCY_CONFLICT.
 */
const MESSAGES = ["Run the database migration", "Run the migration and seed demo data"];
const SHA = ["7c1e04b9a2d3f5e8…", "d40a91c3e7b25f60…"];

export default function mount(root: HTMLElement) {
  const log = $("[data-log]", root);
  const typed = $('[data-n="typed"]', root);
  const calls = $('[data-n="calls"]', root);
  let recorded: number | undefined;
  let nTyped = 0;
  let nCalls = 0;

  const k = (s: string) => `<span class="k">${s}</span>`;
  const str = (s: string) => `<span class="s">"${esc(s)}"</span>`;
  const bool = (b: boolean) => `<span class="b">${b}</span>`;
  const cmd = (m: number) => `<span class="c">$ ntm --robot-send=payments --panes=%14 --op-id=deploy-42 --msg=${esc(JSON.stringify(MESSAGES[m]))}</span>`;
  const op = (m: number, replayed: boolean) =>
    `  ${k('"operation"')}: { ${k('"operation_id"')}: ${str("deploy-42")}, ${k('"status"')}: ${str("completed")}, ${k('"replayed"')}: ${bool(replayed)},\n    ${k('"payload_sha256"')}: ${str(SHA[m]!)}, ${k('"payload_bytes"')}: <span class="n">${MESSAGES[m]!.length}</span>,\n    ${k('"admissions"')}: [{ ${k('"target"')}: ${str("%14")}, ${k('"state"')}: ${str("submitted")} }] }`;

  // At mount this is what the build printed, so nothing is written.
  function write(html: string) {
    put(log, html);
    putText(typed, String(nTyped));
    putText(calls, String(nCalls));
  }

  function send(m: number) {
    nCalls++;
    if (recorded === undefined) {
      recorded = m;
      nTyped++;
      write(`${cmd(m)}\n{ ${k('"success"')}: ${bool(true)}, ${k('"successful"')}: [${str("%14")}],\n${op(m, false)} }\n\n<span class="note">First use of the id: NTM recorded the claim in SQLite, then typed the prompt.</span>`);
    } else if (recorded === m) {
      write(`${cmd(m)}\n{ ${k('"success"')}: ${bool(true)}, ${k('"successful"')}: [${str("%14")}],\n${op(m, true)} }\n\n<span class="note">Same id, same request: the recorded outcome comes back with "replayed": true. Nothing was typed.</span>`);
    } else {
      write(`${cmd(m)}\n{ ${k('"success"')}: ${bool(false)}, ${k('"error_code"')}: ${str("IDEMPOTENCY_CONFLICT")},\n  ${k('"error"')}: ${str("operation ID 'deploy-42' is already bound to a different selector or payload in session 'payments'")},\n  ${k('"hint"')}: ${str("Use a fresh operation ID for a different send, or repeat the original command exactly")} }\n\n<span class="note">The id is bound to a hash of the session, targets and message. A different message under the same id is refused, and nothing is typed.</span>`);
    }
  }

  root.addEventListener("click", (e) => {
    const b = (e.target as Element).closest<HTMLButtonElement>("[data-op]");
    if (!b) return;
    const what = b.dataset.op;
    if (what === "send") send(0);
    else if (what === "retry") send(recorded ?? 0);
    else if (what === "conflict") send(recorded === 1 ? 0 : 1);
    else if (what === "receipt") {
      nCalls++;
      write(
        recorded === undefined
          ? `<span class="c">$ ntm --robot-send-receipt=deploy-42</span>\n{ ${k('"success"')}: ${bool(false)}, ${k('"error_code"')}: ${str("NOT_FOUND")} }\n\n<span class="note">No operation has used this id yet.</span>`
          : `<span class="c">$ ntm --robot-send-receipt=deploy-42</span>\n{ ${k('"success"')}: ${bool(true)}, ${k('"session"')}: ${str("payments")},\n${op(recorded, false).replace(`${k('"replayed"')}: ${bool(false)}, `, "")} }\n\n<span class="note">The receipt holds a hash and a length, never the message itself.</span>`,
      );
    } else {
      recorded = undefined;
      nTyped = 0;
      nCalls = 0;
      write(`<span class="note">No operations yet. Send once, then retry.</span>`);
    }
  });
  write(`<span class="note">No operations yet. Send once, then retry.</span>`);
}
