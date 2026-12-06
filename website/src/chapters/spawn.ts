import { agentColour, facts, verified, type Harness } from "../data";
import { blob } from "../site";
import { chapterClose, chapterOpen, escape, figure, range, section, seg, spell, type Chapter } from "../parts";
import { view } from "../figures/stagger";

export const spawn: Chapter = {
  id: "spawn",
  number: "01",
  label: "Sessions",
  short: "Spawn",
  icon: "panes",
  colour: "#a6e3a1",
  title: "One command starts the whole *swarm*.",
  thesis:
    "One `ntm spawn` opens a tmux session with a titled pane per agent, each launched with its own model, persona and [[Agent Mail]] name. Grow it later with `ntm add`.",
  sections: [
    ["harnesses", "Twelve agent CLIs"],
    ["stagger", "Staggered prompts"],
  ],
  blurb: "One command starts a swarm of mixed coding agents in a named tmux session, each with its own pane, model and Agent Mail identity.",
  facts: [
    [String(facts.harnesses.length), "agent CLIs, declared in one table"],
    [String(facts.harnesses.filter((h) => h.ComposerGated).length), "wait for an empty composer before a prompt"],
    [String(verified.size), "with on-screen delivery confirmation"],
    ["3", "stagger modes: none, fixed, smart"],
  ],
};

/* ---------- One command, taken apart ---------- */

const SESSION = "payments";
const PARTS: [cls: string, text: string, note: string][] = [
  ["an-s", SESSION, "The tmux session, and the first half of every pane’s title."],
  ["an-cc", "--cc=3", "Three Claude Code panes."],
  ["an-cod", "--cod=2", "Two Codex panes."],
  ["an-omp", "--omp=1", "One Oh My Pi pane."],
  ["an-w", "--worktrees", "A git worktree per agent, each on its own branch."],
];
/** The panes that command makes: NTM's titles (session__type_n) and worktree branches (ntm/session/type_n). */
const PANES: [type: string, n: number][] = [
  ["cc", 1],
  ["cc", 2],
  ["cc", 3],
  ["cod", 1],
  ["cod", 2],
  ["omp", 1],
];
const NAMES = ["BlueLake", "GreenCastle", "RedStone", "AmberRiver", "SilverPond", "CoralFox"];

const annotated = () => `<div class="an">
<p class="an-cmd" aria-label="ntm spawn ${SESSION} --cc=3 --cod=2 --omp=1 --worktrees"><span class="an-bin">$ ntm spawn</span> ${PARTS.map(([cls, t], i) => `<span class="an-tok ${cls}"><b>${escape(t)}</b><sup>${i + 1}</sup></span>`).join(" ")}</p>
<ol class="an-notes">${PARTS.map(([cls, , note], i) => `<li class="${cls}"><span class="an-n">${i + 1}</span>${escape(note)}</li>`).join("")}</ol>
<div class="an-out"><p class="micro">What you get: tmux session <code>${SESSION}</code>, ${spell(PANES.length + 1)} panes</p>
<ol class="an-panes"><li class="an-user"><b>${SESSION}__user_0</b><span>your pane</span></li>${PANES.map(
  ([t, n], i) =>
    `<li style="--agent:${agentColour[t]}"><b>${SESSION}__${t}_${n}</b><span class="an-mail">${NAMES[i]}</span><code>ntm/${SESSION}/${t}_${n}</code></li>`,
).join("")}</ol></div>
</div>`;

/* ---------- The harnesses, as capability cards ---------- */

const EXIT: Record<string, string> = {
  double_interrupt: "Ctrl+C twice",
  slash_exit: "/exit",
  escape_interrupt: "Esc, then Ctrl+C",
  escape_clear_eof: "Esc, Ctrl+C, Ctrl+D",
  single_interrupt: "Ctrl+C",
};
const PROVIDER: Record<string, string> = { anthropic: "Anthropic", openai: "OpenAI", google: "Google", xai: "xAI" };
const NAME: Record<string, string> = { oc: "OpenCode" };
const ctx = (n: number) => (n >= 1e6 ? `${n / 1e6}M` : `${Math.round(n / 1000)}K`);

/** What a harness can do, as NTM declares it: only what it has, most telling first. */
const caps = (h: Harness): [cls: string, text: string, title: string][] => {
  const out: [string, string, string][] = [];
  if (verified.has(h.Type)) out.push(["c-verify", "checked on screen", "After Enter, NTM reads the pane again to confirm the prompt was submitted"]);
  if (h.ComposerGated) out.push(["c-gate", "waits for composer", "A prompt goes in only once the agent’s composer is empty"]);
  if (h.SupportsBuiltinCompact) out.push(["c-cmd", h.BuiltinCompactCommand, "Built-in compaction NTM can trigger"]);
  if (h.SupportsHistoryClear) out.push(["c-cmd", h.HistoryClearCommand, "Built-in history clear NTM can trigger"]);
  if (h.CAAMTool) out.push(["c-caam", "CAAM swap", "Accounts can be switched through CAAM when one runs out of quota"]);
  return out;
};
const score = (h: Harness) => Number(verified.has(h.Type)) * 4 + Number(h.ComposerGated) * 2 + Number(h.SupportsBuiltinCompact) + Number(h.SupportsHistoryClear) + Number(Boolean(h.CAAMTool));

const harnessCards = () => {
  const max = Math.log(Math.max(...facts.harnesses.map((h) => h.DefaultContextWindow)));
  const min = Math.log(Math.min(...facts.harnesses.map((h) => h.DefaultContextWindow))) - 0.6;
  // Most capable first; the sort is stable, so ties keep NTM's own order.
  const sorted = [...facts.harnesses].sort((a, b) => score(b) - score(a));
  const all = facts.harnesses.every((h) => h.SupportsAutomatedDelivery && h.SupportsAutomatedRelaunch);
  return `<ol class="hz">${sorted
    .map((h) => {
      const c = caps(h);
      const w = ((Math.log(h.DefaultContextWindow) - min) / (max - min)) * 100;
      return `<li class="hz-card" style="--agent:${agentColour[h.Type] ?? "#cdd6f4"}">
<p class="hz-top"><i aria-hidden="true"></i><b>${escape(NAME[h.Type] ?? h.DisplayName)}</b><code>--${escape(h.Type)}</code></p>
<p class="hz-ctx"><span class="hz-bar" aria-hidden="true"><i style="width:${w.toFixed(1)}%"></i></span><span>${ctx(h.DefaultContextWindow)} context${PROVIDER[h.Provider] ? ` · ${PROVIDER[h.Provider]}` : ""}</span></p>
${c.length ? `<ul class="hz-caps">${c.map(([cls, t, title]) => `<li class="${cls}" title="${escape(title)}">${escape(t)}</li>`).join("")}</ul>` : `<p class="hz-plain">Plain prompt delivery</p>`}
<p class="hz-keys">Exit <kbd>${escape(EXIT[h.GracefulExit] ?? h.GracefulExit)}</kbd>${h.NeedsDoubleEnter ? " · Enter twice" : ""}</p>
</li>`;
    })
    .join("")}</ol>${all ? `<p class="hz-all">All ${spell(facts.harnesses.length)} take automated prompts and automated relaunches. Any other CLI joins as a TOML plugin with its own readiness patterns.</p>` : ""}`;
};

export function renderSpawn() {
  const gated = facts.harnesses.filter((h) => h.ComposerGated).length;
  // The figure opens on its default, drawn here, so it keeps its size when its script takes over.
  const chart = view(5, true, 90);
  return (
    chapterOpen(spawn) +
    section({
      id: "harnesses",
      eyebrow: "ntm spawn",
      title: "One command, a session of *named agents*.",
      kicker: `Each flag is a kind of agent and a count. Launching, prompting, compacting, rotating and restarting all read one declarative table of twelve CLIs; ${spell(gated)} of them get a prompt only once their composer is empty.`,
      more: ["Read capabilities.go", blob("internal/agent/capabilities.go")],
      body:
        figure({
          name: "spawn-cmd",
          todo: "The spawn command, taken apart",
          kind: "source",
          source: ["spawn"],
          body: annotated(),
          note: "Pane titles and branches follow NTM’s own formats (`session__type_n`, `ntm/session/type_n`). Agent Mail picks each agent’s name at spawn; these six are examples.",
        }) +
        figure({
          name: "harnesses",
          todo: "Every built-in harness, most capable first",
          kind: "source",
          source: ["harnesses", "send"],
          body: harnessCards(),
          note: "Cards from `agent.AllHarnesses()`; context bars on a log scale.",
        }),
    }) +
    section({
      id: "stagger",
      eyebrow: "Thundering herd",
      title: "Agents that start together shouldn’t chase *one task*.",
      guide: {
        see: "One lane per agent: when each gets its first prompt, and which ready task it claims.",
        try: "Switch to “No stagger”: five agents told “pick the best ready task” at once all go for the same one.",
        why: "`--stagger-mode=fixed` spaces their first prompts so each claims its own; `smart` paces them from learned rate-limit timing.",
      },
      more: ["Spawn options in the README", blob("README.md#staggered-prompts-thundering-herd-prevention")],
      layout: "split",
      body: figure({
        name: "stagger",
        todo: "Change the spacing and watch who gets which task",
        kind: "example",
        source: ["spawn"],
        body: `<div class="controls"><div class="full">${seg("mode", "Stagger mode", [["fixed", "--stagger-mode=fixed"], ["none", "No stagger"]], "fixed")}</div>${range("delay", "Delay between prompts", 15, 180, 15, 90, "90 s")}${range("agents", "Agents", 2, 8, 1, 5, "5")}</div>
<svg class="chart stagger-art" viewBox="${chart.viewBox}" role="img" aria-label="A timeline with one lane per agent, showing when each agent receives its prompt and which task it claims.">${chart.inner}</svg>
<p class="verdict-line" data-verdict aria-live="polite">${chart.verdict}</p>`,
        note: "Agents that spawn swarms get the same pacing: `--robot-spawn --spawn-stagger-mode=fixed`.",
      }),
    }) +
    chapterClose
  );
}
