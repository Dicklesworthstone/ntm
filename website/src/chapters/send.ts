import { facts, verified } from "../data";
import { blob } from "../site";
import { chapterClose, chapterOpen, embed, figure, section, seg, toggle, type Chapter } from "../parts";

export const send: Chapter = {
  id: "send",
  number: "03",
  label: "Delivery",
  short: "Send",
  icon: "send",
  colour: "#89b4fa",
  title: "A prompt is sent when *the agent has it*.",
  thesis:
    "`tmux send-keys` types and returns; it can’t tell if the agent was ready, if a menu ate the Enter, or if the pane now runs something else. NTM checks all three before it reports a delivery.",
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

export function renderSend() {
  const harness = Object.fromEntries(
    facts.harnesses.map((h) => [h.Type, { name: h.DisplayName, gated: h.ComposerGated, double: h.NeedsDoubleEnter, verified: verified.has(h.Type) }]),
  );
  return (
    chapterOpen(send) +
    section({
      id: "delivery",
      eyebrow: "ntm send",
      title: "Seven steps between *your prompt and Enter*.",
      kicker:
        "Pick an agent and a prompt, then break something. Every step follows the send path that `ntm send`, `--robot-send` and the REST API share.",
      more: ["Read the send path", blob("internal/tmux/session.go")],
      body: figure({
        name: "delivery",
        todo: "Choose an agent and a prompt, then add trouble",
        kind: "example",
        source: ["send", "dispatch"],
        room: [1520, 1070, 780],
        body: `<div class="delivery">
<div class="delivery-in">
<div class="field"><span>Agent</span>${seg("agent", "Agent", [["cc", "Claude Code"], ["cod", "Codex"], ["grok", "Grok Build"], ["oc", "OpenCode"], ["gmi", "Gemini CLI"]], "cc")}</div>
<div class="field"><span>Prompt</span><div class="presets" role="group" aria-label="Example prompts">${PROMPTS.map(([l], i) => `<button type="button" class="tag" data-prompt="${i}" aria-pressed="${i === 1}">${l}</button>`).join("")}</div><textarea class="prompt-box" rows="3" spellcheck="false" aria-label="Prompt text" data-prompt-text>${PROMPTS[1]![1]}</textarea></div>
<div class="field"><span>Trouble</span><div class="toggles">${toggle("busy", "Agent is mid-turn")}${toggle("respawned", "Pane was respawned")}${toggle("swallow", "A menu eats the Enter")}</div></div>
</div>
<ol class="steps" data-steps aria-live="polite"></ol>
<p class="outcome" data-outcome></p>
</div>${embed("harness", harness)}${embed("prompts", PROMPTS)}`,
        note: "A worked example drawn by the page, following internal/tmux/session.go (`needsBufferSend`, the guarded key sends and the `Verify…SubmissionContext` functions) and internal/dispatch. Gemini CLI, Antigravity, Cursor, Windsurf, Aider and Ollama have no post-send screen check yet; their sends are reported once tmux accepts the keys.",
      }),
    }) +
    section({
      id: "receipts",
      eyebrow: "Idempotent sends",
      title: "Retry a send *without sending twice*.",
      kicker:
        "Agents retry when a call times out. With `--op-id`, NTM records the send in SQLite before touching a pane; a retry gets the recorded outcome back and types nothing, and a different message under the same id is refused.",
      more: ["Read send_idempotency.go", blob("internal/robot/send_idempotency.go")],
      layout: "split",
      body: figure({
        name: "receipts",
        todo: "Send, then retry the way a flaky client would",
        kind: "example",
        source: ["idempotency"],
        room: [500, 400, 410],
        body: `<div class="presets" role="group" aria-label="Requests">
<button type="button" class="preset" data-op="send">Send with --op-id=deploy-42</button>
<button type="button" class="preset" data-op="retry">Retry the same request</button>
<button type="button" class="preset" data-op="conflict">Same id, new message</button>
<button type="button" class="preset" data-op="receipt">Look up the receipt</button>
<button type="button" class="preset ghost" data-op="reset">Start over</button></div>
<pre class="well log" data-log aria-live="polite"></pre>
<p class="tally small"><b data-n="typed">0</b> prompts typed into panes <span class="sep"></span> <b data-n="calls">0</b> calls</p>`,
        note: "Receipts store a SHA-256 of the message and its length, never the text. `ntm --robot-send-receipt=deploy-42` reads one back. Per target, the admission state is one of `submitted`, `rejected`, `not_attempted` or `unknown`.",
      }),
    }) +
    chapterClose
  );
}
