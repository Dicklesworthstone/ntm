import { agentColour, facts, verified } from "../data";
import { blob } from "../site";
import { chapterClose, chapterOpen, escape, figure, range, section, seg, spell, type Chapter } from "../parts";
import { chartHeight } from "../figures/stagger";

export const spawn: Chapter = {
  id: "spawn",
  number: "01",
  label: "Sessions",
  short: "Spawn",
  icon: "panes",
  colour: "#a6e3a1",
  title: "One command starts *the whole swarm*.",
  thesis:
    "`ntm spawn payments --cc=3 --cod=2 --omp=1` opens a tmux session with one titled pane per agent (`payments__cc_1`, `payments__cod_2`), each launched with its own model, persona and Agent Mail name. Grow it later with `ntm add`, or give every agent its own git worktree with `--worktrees`.",
  sections: [
    ["harnesses", "Twelve agent CLIs"],
    ["stagger", "Staggered prompts"],
  ],
  blurb: "One command starts a swarm of mixed coding agents in a named tmux session, each with its own pane, model and Agent Mail identity.",
  facts: [
    [String(facts.harnesses.length), "agent CLIs, declared in one table"],
    [String(facts.harnesses.filter((h) => h.ComposerGated).length), "wait for an empty composer before a prompt"],
    [String(verified.size), "have every send checked on screen"],
    ["3", "stagger modes: none, fixed, smart"],
  ],
};

const EXIT: Record<string, string> = {
  double_interrupt: "Ctrl+C twice",
  slash_exit: "/exit",
  escape_interrupt: "Esc, then Ctrl+C",
  escape_clear_eof: "Esc, Ctrl+C, Ctrl+D",
  single_interrupt: "Ctrl+C",
};
const PROVIDER: Record<string, string> = { anthropic: "Anthropic", openai: "OpenAI", google: "Google", xai: "xAI" };
const window = (n: number) => (n >= 1e6 ? `${n / 1e6}M` : `${Math.round(n / 1000)}K`);
const yes = '<span class="yes" aria-label="yes">✓</span>';
const no = '<span class="no" aria-label="no">–</span>';

const harnessTable = () => `<div class="table-scroll" tabindex="0" role="region" aria-label="Built-in harnesses table"><table class="data harness">
<thead><tr><th scope="col">Agent CLI</th><th scope="col">Provider</th><th scope="col">Enter</th><th scope="col">Exit</th><th scope="col">Compact</th><th scope="col">Waits for an empty composer</th><th scope="col">Context window</th><th scope="col">Send checked on screen</th></tr></thead>
<tbody>${facts.harnesses
  .map(
    (h) => `<tr style="--agent:${agentColour[h.Type] ?? "#cdd6f4"}"><th scope="row"><span class="agent"><i></i><b>${escape(h.DisplayName)}</b><code>--${escape(h.Type)}</code></span></th><td>${escape(PROVIDER[h.Provider] ?? h.Provider)}</td><td>${h.NeedsDoubleEnter ? "twice" : "once"}</td><td>${escape(EXIT[h.GracefulExit] ?? h.GracefulExit)}</td><td>${h.SupportsBuiltinCompact ? `<code>${escape(h.BuiltinCompactCommand)}</code>` : no}</td><td>${h.ComposerGated ? yes : no}</td><td class="num">${window(h.DefaultContextWindow)}</td><td>${verified.has(h.Type) ? yes : no}</td></tr>`,
  )
  .join("")}</tbody></table></div>`;

export function renderSpawn() {
  const gated = facts.harnesses.filter((h) => h.ComposerGated).length;
  return (
    chapterOpen(spawn) +
    section({
      id: "harnesses",
      eyebrow: "Built-in harnesses",
      title: "Twelve agent CLIs, *one table*.",
      kicker: `Launching, prompting, compacting, rotating and restarting all read one declarative table: how each CLI takes Enter, how it quits, its compact command, its context window, and whether a prompt must wait for an empty composer (${spell(gated)} of them).`,
      more: ["Read capabilities.go", blob("internal/agent/capabilities.go")],
      body: figure({
        name: "harnesses",
        todo: "Every built-in harness, as NTM declares it",
        kind: "source",
        source: ["harnesses", "send"],
        body: harnessTable(),
        note: "Rows come from `agent.AllHarnesses()` and the last column from the `Verify…SubmissionContext` functions in internal/tmux, read when this page was built. Custom agents can be added as TOML plugins with their own readiness patterns. Cursor, Windsurf, Aider and Ollama are recognised from a few generic screen patterns, so expect less precise state readings for them than for the others.",
      }),
    }) +
    section({
      id: "stagger",
      eyebrow: "Thundering herd",
      title: "Agents that start together *shouldn’t chase one task*.",
      kicker:
        "Five agents told “pick the best ready task” at the same second all get the same answer, and only one can claim it. `--stagger-mode=fixed --stagger-delay=90s` spaces their first prompts so each has claimed something before the next one looks; `smart` uses learned rate-limit timing.",
      more: ["Spawn options in the README", blob("README.md#staggered-prompts-thundering-herd-prevention")],
      layout: "split",
      body: figure({
        name: "stagger",
        todo: "Change the spacing and watch who gets which task",
        kind: "example",
        source: ["spawn"],
        room: [530, 540, 550],
        body: `<div class="controls"><div class="full">${seg("mode", "Stagger mode", [["none", "No stagger"], ["fixed", "--stagger-mode=fixed"]], "none")}</div>${range("delay", "Delay between prompts", 15, 180, 15, 90, "90 s", true)}${range("agents", "Agents", 2, 8, 1, 5, "5")}</div>
<svg class="chart stagger-art" viewBox="0 0 640 ${chartHeight(5)}" role="img" aria-label="A timeline with one lane per agent, showing when each agent receives its prompt and which task it claims."></svg>
<p class="verdict-line" data-verdict aria-live="polite"></p>`,
        note: "Each agent reads the ready queue a few seconds after its prompt arrives and goes for the top task. Only one claim on a task can succeed; the others have to look again, which costs them a turn. The same `--spawn-stagger-*` flags pace `--robot-spawn` and assignment prompts.",
      }),
    }) +
    chapterClose
  );
}
