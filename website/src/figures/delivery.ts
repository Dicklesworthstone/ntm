import { $, embedded, engine, esc, segmented, type Engine } from "./lib";

/**
 * The send path, step by step. Whether a prompt goes in as typed keys or one bracketed paste is decided by NTM's own
 * needsBufferSend (internal/tmux, engine pasteOrType): the build printed its answer for every agent and preset, and
 * the engine answers again here, for those and for anything typed into the box. The other steps follow the send path
 * in internal/tmux and internal/dispatch.
 */
export interface H {
  name: string;
  gated: boolean;
  double: boolean;
  verified: boolean;
}

/** The rule in needsBufferSend (internal/tmux/session.go) that sends a prompt as a paste, in words. */
const FILENAME = /(^|[^\w.])[\w-]+\.[\w-]+/;
export function transport(agent: string, text: string): [paste: boolean, why: string] {
  const nl = text.includes("\n");
  switch (agent) {
    case "cc":
      if (nl) return [true, "The prompt has a newline. Typed keys would drop it; a paste keeps it."];
      if (/[/@]/.test(text)) return [true, "The prompt contains “/” or “@”. Typed one key at a time, Claude Code’s file and @-mention picker can open mid-word and take the Enter, so it goes in as one bracketed paste (#198)."];
      if (FILENAME.test(text)) return [true, "The prompt names a file (name.ext). Typed one key at a time, Claude Code’s picker can open mid-word and take the Enter, so it goes in as one bracketed paste (#198)."];
      return [false, "Plain text on one line: typed with send-keys."];
    case "cod":
      if (nl) return [true, "The prompt has a newline, so it goes in as one bracketed paste."];
      if (text.length > 512) return [true, `${text.length} characters is over 512. Typed, Codex would collapse it to “[Pasted Content]” and might not run it, so it goes in as one bracketed paste.`];
      return [false, `${text.length} characters on one line: typed with send-keys.`];
    case "oc":
      return [true, "OpenCode drops or half-paints typed bursts even a few hundred bytes long (GH #333), so every prompt goes in as a bracketed paste."];
    default:
      return nl ? [true, "The prompt has a newline. tmux 3.6+ drops newlines from typed keys, so it goes in as a paste."] : [false, "Plain text on one line: typed with send-keys."];
  }
}

const RESCUE: Record<string, string> = {
  cc: "presses Escape once to close the picker, then Enter",
  cod: "presses Enter once more",
  grok: "presses Enter once more",
  oc: "presses Enter once more",
};

type Mark = "ok" | "wait" | "skip" | "fail" | "na";
export interface Trouble {
  busy: boolean;
  respawned: boolean;
  swallow: boolean;
}

/** The seven steps for one agent, prompt and set of troubles; `decided` is NTM's paste-or-type answer. Shared with the build. */
export function sendPath(h: H, agent: string, text: string, trouble: Trouble, decided: boolean | undefined) {
  const pane = `payments__${agent}_1`;
  const steps: [Mark, string, string][] = [];
  steps.push(["ok", "Resolve the target", `${pane} is pane <code>%14</code>. Everything after this addresses the physical pane id, so a renumbered or moved pane can’t be mistaken for it.`]);
  if (!text.trim()) {
    steps.push(["fail", "Check the prompt", "The prompt is empty. NTM refuses to send nothing."]);
  } else if (h.gated) {
    steps.push(
      trouble.busy
        ? ["wait", "Wait until it can take input", `The pane reads as working, so its recommendation is <code>DO_NOT_INTERRUPT</code>. The send holds until ${esc(h.name)}’s composer is empty, then goes ahead.`]
        : ["ok", "Wait until it can take input", `${esc(h.name)} is idle and its composer is empty.`],
    );
  } else {
    steps.push(["skip", "Wait until it can take input", `NTM sends to ${esc(h.name)} straight away.`]);
  }
  const blocked = steps.some((s) => s[0] === "fail");
  const [guess, rule] = transport(agent, text);
  const paste = decided ?? guess;
  const why = paste === guess ? rule : paste ? "NTM’s send path delivers this prompt as one bracketed paste." : "NTM’s send path types this prompt with send-keys.";
  const pills = `<span class="tp-pills"><span class="${paste ? "" : "on"}">typed keys</span><span class="${paste ? "on" : ""}">bracketed paste</span><span class="tp-go" data-tp>needsBufferSend</span></span>`;
  steps.push(blocked ? ["na", "Pick the transport", "Not reached."] : ["ok", paste ? "Pick the transport: bracketed paste" : "Pick the transport: typed keys", `${pills}${why}`]);
  if (blocked) steps.push(["na", "Fence the pane’s identity", "Not reached."]);
  else if (trouble.respawned)
    steps.push(["fail", "Fence the pane’s identity", "Every key goes through <code>tmux if-shell -F</code>, which checks in one step that %14 still runs the process NTM launched, is still marked as this agent, isn’t dead and hasn’t dropped to a shell. The process changed, so tmux sends nothing and the send fails, naming the new process."]);
  else steps.push(["ok", "Fence the pane’s identity", "<code>tmux if-shell -F</code> checks, in one step, that %14 still runs the process NTM launched, is still marked as this agent, isn’t dead and hasn’t dropped to a shell. It passes, so the keys go in."]);
  const stopped = steps.some((s) => s[0] === "fail");
  steps.push(stopped ? ["na", "Submit", "Not reached."] : ["ok", "Submit", h.double ? `Enter, then Enter again: ${esc(h.name)} needs two.` : "Enter."]);
  let result: [Mark, string];
  if (stopped) {
    steps.push(["na", "Confirm on screen", "Not reached."]);
    result = ["fail", trouble.respawned ? "Not delivered, and reported as a failure. Nothing was typed into the new process." : "Nothing to send."];
  } else if (h.verified) {
    if (trouble.swallow) {
      steps.push(["ok", "Confirm on screen", `NTM reads the pane again: the prompt is still sitting in the composer, so the Enter went elsewhere. It ${RESCUE[agent] ?? "presses Enter once more"}, then polls until the composer is empty. If the prompt were still there, the send would fail instead of reporting success.`]);
      result = ["ok", "Submitted, after one rescue. The receipt records that it needed one."];
    } else {
      steps.push(["ok", "Confirm on screen", "NTM reads the pane again: the composer is empty and the agent has started. Submission confirmed."]);
      result = ["ok", "Submitted, and confirmed on screen."];
    }
  } else {
    steps.push(["skip", "Confirm on screen", `NTM reports the send to ${esc(h.name)} once tmux accepts the keys.`]);
    result = ["ok", "Sent: tmux accepted the keys."];
  }
  steps.push(["ok", "Record the outcome", "The result goes into the JSON envelope and, with <code>--op-id</code>, into a receipt."]);
  return {
    list: steps.map(([m, t, d], i) => `<li class="${m}"><span class="n">${i + 1}</span><div><b>${esc(t)}</b><p>${d}</p></div></li>`).join(""),
    outcome: result,
  };
}

const fmt = (ms: number) => `${ms < 0.1 ? "<0.1" : ms < 10 ? ms.toFixed(1) : ms.toFixed(0)} ms · Go → wasm`;

export default function mount(root: HTMLElement) {
  const harness = embedded<Record<string, H>>(root, "harness");
  const prompts = embedded<[string, string][]>(root, "prompts");
  /** The build's answers: printed[agent][preset] is true where NTM pastes. */
  const printed = embedded<Record<string, boolean[]>>(root, "pastes");
  const area = $<HTMLTextAreaElement>("[data-prompt-text]", root);
  const list = $("[data-steps]", root);
  const outcome = $("[data-outcome]", root);
  const time = $("[data-time]", root);
  const parity = $("[data-parity]", root);
  let agent = "cc";
  let preset: number | undefined = 1;
  const trouble: Trouble = { busy: false, respawned: false, swallow: false };
  let decided: boolean | undefined = printed[agent]?.[1];
  let eng: Engine | undefined;

  function draw() {
    const r = sendPath(harness[agent]!, agent, area.value, trouble, decided);
    list.innerHTML = r.list;
    outcome.className = `outcome ${r.outcome[0]}`;
    outcome.textContent = r.outcome[1];
  }

  /** NTM's answer for this agent and text: the build's at once for a preset, then the engine's, checked against it. */
  let asked = 0;
  function decide() {
    const n = ++asked;
    const text = area.value;
    const known = preset === undefined ? undefined : printed[agent]?.[preset];
    decided = known;
    draw();
    if (!eng) return;
    eng.timed.pasteOrType({ agent_type: agent, text }).then(
      ([r, ms]) => {
        if (n !== asked) return;
        decided = r.paste;
        time.dataset.state = "live";
        $("[data-ms]", time).textContent = fmt(ms);
        parity.dataset.state = known === undefined ? "yours" : known === r.paste ? "match" : "differ";
        parity.textContent = known === undefined ? "Your prompt, answered live" : known === r.paste ? "✓ Same answer as the build" : "Differs from the build";
        draw();
      },
      (err) => console.error(err),
    );
  }

  segmented(root, "agent", (v) => {
    agent = v;
    decide();
  });
  for (const b of root.querySelectorAll<HTMLButtonElement>("[data-prompt]")) {
    b.addEventListener("click", () => {
      for (const o of root.querySelectorAll("[data-prompt]")) o.setAttribute("aria-pressed", String(o === b));
      preset = Number(b.dataset.prompt);
      area.value = prompts[preset]![1];
      decide();
    });
  }
  area.addEventListener("input", () => {
    for (const o of root.querySelectorAll("[data-prompt]")) o.setAttribute("aria-pressed", "false");
    preset = undefined;
    decide();
  });
  for (const k of ["busy", "respawned", "swallow"] as const) {
    const b = root.querySelector<HTMLButtonElement>(`[data-toggle="${k}"]`)!;
    b.addEventListener("click", () => {
      trouble[k] = !trouble[k];
      b.setAttribute("aria-pressed", String(trouble[k]));
      draw();
    });
  }
  draw();
  engine().then(
    (e) => {
      eng = e;
      root.dataset.live = "";
      decide();
    },
    (err) => console.error(err),
  );
}
