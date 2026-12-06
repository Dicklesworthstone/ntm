import { facts, verified } from "../data";
import { blob, tree } from "../site";
import { sendPath, type H } from "../figures/delivery";
import { chapterClose, chapterOpen, embed, escape, figure, section, seg, spell, toggle, type Chapter } from "../parts";
import { go } from "./_go-at-build";

export const send: Chapter = {
  id: "send",
  number: "03",
  label: "Delivery",
  short: "Send",
  icon: "send",
  colour: "#89b4fa",
  title: "A prompt is sent when the agent *has it*.",
  thesis: "`tmux send-keys` types and returns. `ntm send` checks that the agent could take the prompt, that Enter landed and that the pane still runs the same agent before it reports a delivery.",
  sections: [
    ["delivery", "The send path"],
    ["receipts", "Retries and receipts"],
  ],
  blurb: "NTM checks readiness, picks a safe transport, fences the pane's identity and confirms submission before it reports a prompt as delivered.",
  facts: [
    ["7", "steps between your prompt and Enter"],
    ["2", "transports: typed keys or one bracketed paste"],
    ["1", "atomic tmux check of the pane’s identity before keys go in"],
    ["0", "prompts typed twice when a send is retried with `--op-id`"],
  ],
};

const PROMPTS: [label: string, text: string][] = [
  ["Plain sentence", "Summarize your current blockers in three bullets."],
  ["Mentions a path", "Fix the flaky test in internal/settle/batch_test.go"],
  ["@-mention", "Review @docs/PLAN.md against what you built today."],
  ["Long spec", "Implement retry with exponential backoff for webhook delivery. ".repeat(9).trim()],
  ["Two lines", "Run the test suite.\nThen report any failures with file and line."],
];
const AGENTS: [string, string][] = [
  ["cc", "Claude Code"],
  ["cod", "Codex"],
  ["grok", "Grok Build"],
  ["oc", "OpenCode"],
  ["omp", "Oh My Pi"],
];

/** tmux send-keys against ntm send, on the three things a send can get wrong. */
const versus = () => {
  const gated = facts.harnesses.filter((h) => h.ComposerGated).length;
  const rows: [string, string, string][] = [
    ["Could the agent take it?", "Types into the pane mid-turn or not.", `Waits for an idle pane and an empty composer on the ${spell(gated)} CLIs that need one.`],
    ["Did Enter land?", "Returns once tmux has the keys.", `Reads the screen again on ${spell(verified.size)} CLIs: a swallowed Enter is rescued, or the send fails.`],
    ["Same agent as before?", "Types into whatever runs there now.", "Fences every key with one tmux check: same process, same agent, not a shell."],
  ];
  return `<div class="vs reveal"><table class="vs-t"><caption class="micro">What a send checks</caption><thead><tr><th scope="col"><span class="sr">Check</span></th><th scope="col"><code>tmux send-keys</code></th><th scope="col"><code>ntm send</code></th></tr></thead><tbody>${rows
    .map(([q, a, b]) => `<tr><th scope="row">${escape(q)}</th><td class="vs-no"><i aria-hidden="true"></i>${escape(a)}</td><td class="vs-yes"><i aria-hidden="true"></i>${escape(b)}</td></tr>`)
    .join("")}</tbody></table></div>`;
};

export function renderSend() {
  const harness: Record<string, H> = Object.fromEntries(
    facts.harnesses.map((h) => [h.Type, { name: h.DisplayName, gated: h.ComposerGated, double: h.NeedsDoubleEnter, verified: verified.has(h.Type) }]),
  );
  // NTM's needsBufferSend, asked at build for every agent and preset; the page asks the engine again.
  const pastes = Object.fromEntries(AGENTS.map(([a]) => [a, PROMPTS.map(([, text]) => go("pasteOrType", { agent_type: a, text }).paste)]));
  const first = sendPath(harness.cc!, "cc", PROMPTS[1]![1], { busy: false, respawned: false, swallow: false }, pastes.cc![1]);
  return (
    chapterOpen(send) +
    section({
      id: "delivery",
      eyebrow: "ntm send",
      title: "Seven steps between your prompt and *Enter*.",
      kicker:
        "Pick an agent and a prompt, then break something. Every step follows the send path that `ntm send`, `--robot-send` and the REST API share; the transport is chosen by NTM’s own Go, running in this tab.",
      more: ["Read the send path", blob("internal/tmux/session.go")],
      body:
        versus() +
        figure({
          name: "delivery",
          todo: "Choose an agent and a prompt, then add trouble",
          kind: "live",
          source: ["send", "dispatch"],
          room: [1682, 1170, 967],
          body: `<div class="delivery">
<div class="delivery-in">
<div class="field"><span>Agent</span>${seg("agent", "Agent", AGENTS, "cc")}</div>
<div class="field"><span>Prompt</span><div class="presets" role="group" aria-label="Example prompts">${PROMPTS.map(([l], i) => `<button type="button" class="tag" data-prompt="${i}" aria-pressed="${i === 1}">${l}</button>`).join("")}</div><textarea class="prompt-box" rows="3" spellcheck="false" aria-label="Prompt text" data-prompt-text>${escape(PROMPTS[1]![1])}</textarea></div>
<div class="field"><span>Trouble</span><div class="toggles">${toggle("busy", "Agent is mid-turn")}${toggle("respawned", "Pane was respawned")}${toggle("swallow", "A menu eats the Enter")}</div></div>
<p class="gx-time" data-time><i aria-hidden="true"></i><span>internal/tmux · pasteOrType</span><span data-ms>printed at build</span></p>
</div>
<ol class="steps" data-steps aria-live="polite">${first.list}</ol>
<p class="outcome ${first.outcome[0]}" data-outcome>${escape(first.outcome[1])}</p>
</div>
<p class="gx-foot"><span class="gx-parity" data-parity>Printed at build by the same Go</span><span class="gx-pkgs"><a class="src" href="${tree("internal/tmux")}"><i></i>internal/tmux</a></span></p>${embed("harness", harness)}${embed("prompts", PROMPTS)}${embed("pastes", pastes)}`,
          note: "Every send gets the transport choice and identity fence. Claude Code, Codex, Grok Build, OpenCode, Oh My Pi and Pi are also confirmed on screen.",
        }),
    }) +
    section({
      id: "receipts",
      eyebrow: "Idempotent sends",
      title: "Retry a send without sending *twice*.",
      guide: {
        see: "A send with `--op-id`, recorded in SQLite before NTM touches a pane, and what each request after it gets back.",
        try: "Send, retry the same request, then send a new message under the same id.",
        why: "Agents retry when a call times out. A retry gets the recorded outcome back and types nothing; a different message under the same id is refused.",
      },
      more: ["Read send_idempotency.go", blob("internal/robot/send_idempotency.go")],
      layout: "split",
      body: figure({
        name: "receipts",
        todo: "Send, then retry the way a flaky client would",
        kind: "example",
        source: ["idempotency"],
        room: [505, 400, 410],
        body: `<div class="presets" role="group" aria-label="Requests">
<button type="button" class="preset" data-op="send">Send with --op-id=deploy-42</button>
<button type="button" class="preset" data-op="retry">Retry the same request</button>
<button type="button" class="preset" data-op="conflict">Same id, new message</button>
<button type="button" class="preset" data-op="receipt">Look up the receipt</button>
<button type="button" class="preset ghost" data-op="reset">Start over</button></div>
<pre class="well log" data-log aria-live="polite"></pre>
<p class="tally small"><b data-n="typed">0</b> prompts typed into panes <span class="sep"></span> <b data-n="calls">0</b> calls</p>`,
        note: "Receipts keep a SHA-256 and length, never the text. `ntm --robot-send-receipt=deploy-42` reads one back.",
      }),
    }) +
    chapterClose
  );
}
