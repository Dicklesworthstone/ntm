import { $, $$, embedded, engine, engineStatus, esc, latest } from "./lib";

interface Verdict {
  command: string;
  action: string;
  reason?: string;
}
const ACTION: Record<string, [string, string]> = {
  block: ["block", "Blocked"],
  approve: ["approve", "Needs approval"],
  allow: ["allow", "Allowed"],
};

export default function mount(root: HTMLElement) {
  const verdicts = embedded<Verdict[]>(root, "verdicts");
  const input = $<HTMLInputElement>("[data-cmd]", root);
  const big = $("[data-verdict]", root);
  const reason = $("[data-reason]", root);
  const status = engineStatus($("[data-engine]", root), "internal/policy");
  let check: ((cmd: string) => void) | undefined;

  function show(v: Verdict) {
    const [cls, label] = ACTION[v.action] ?? ACTION.allow!;
    big.className = `verdict-big ${cls}`;
    big.textContent = label;
    reason.innerHTML = v.reason ? esc(v.reason) : input.value.trim() ? "No rule matched, so the command runs." : "Type a command.";
  }
  function evaluate() {
    const cmd = input.value;
    if (check) return check(cmd);
    const known = verdicts.find((v) => v.command === cmd);
    if (known) show(known);
  }

  for (const b of $$<HTMLButtonElement>("[data-i]", root)) {
    b.addEventListener("click", () => {
      for (const o of $$("[data-i]", root)) o.setAttribute("aria-pressed", String(o === b));
      input.value = verdicts[Number(b.dataset.i)]!.command;
      evaluate();
    });
  }
  input.addEventListener("input", () => {
    for (const o of $$("[data-i]", root)) o.setAttribute("aria-pressed", String(verdicts[Number(o.dataset.i)]!.command === input.value));
    if (check) evaluate();
  });

  engine()
    .then((e) => {
      // The engine answers from its worker; while typing, only the answer for the newest command is shown.
      check = latest(async (cmd: string): Promise<Verdict> => ({ command: cmd, ...(JSON.parse(await e.check(cmd)) as { action: string; reason?: string }) }), show);
      status.ok();
      root.dataset.live = "";
      evaluate();
    })
    .catch((err) => {
      console.error(err);
      status.fail();
      input.readOnly = true;
    });
}
