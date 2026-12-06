import { facts, presets } from "../data";
import { blob } from "../site";
import { chapterClose, chapterOpen, copy, embed, escape, figure, icon, section, spell, type Chapter, type ICONS } from "../parts";
import * as P from "../figures/_policy-view";
import { go } from "./_go-at-build";
import { foot, timing } from "./_live";

const count = (a: string) => facts.policy.rules.filter((r) => r.action === a).length;

export const protect: Chapter = {
  id: "protect",
  number: "05",
  label: "Safety",
  short: "Protect",
  icon: "shield",
  colour: "#f38ba8",
  title: "Destructive commands stop at the *hook*.",
  thesis:
    "Every Claude Code agent NTM launches checks each shell command against NTM’s policy before it runs, even under `--dangerously-skip-permissions`, and a `git reset --hard` hidden in `$(…)` is caught like the plain one.",
  sections: [
    ["policy", "Take a command apart"],
    ["lanes", "A guard on every lane"],
    ["approvals", "Two-person approvals"],
  ],
  blurb: "NTM puts a policy hook in front of every Claude Code agent's shell commands, blocking hard resets, force pushes and recursive deletes even when they are chained or hidden in substitutions.",
  facts: [
    [String(count("block")), "command patterns blocked by default"],
    [String(count("approve")), "that need approval first"],
    [String(count("allow")), "safe forms explicitly allowed"],
    ["2", "people to take a lease from another agent"],
  ],
};

/** The examples the figure offers: the presets that chain or nest, where taking the command apart matters. */
const PICKS = [1, 8, 10, 4, 3];
/** Each pick taken apart by NTM's policy at build, as the page asks it again. */
const explained = PICKS.map((k) => {
  const { label, command } = presets.policy[k]!;
  return { id: `p${k}`, label, input: { command }, output: go("explain", { command }) };
});

/** A force-release, step by step: icon, step, the approval's state, what happens, and what guards it. */
const FLOW: [icon: keyof typeof ICONS, name: string, state: string, what: string, guard: string][] = [
  ["lock", "Request", "pending", "An agent asks to force-release another agent’s reservation. Nothing is released yet.", "Policy `never` refuses it outright."],
  ["user", "Approve", "approved", "A different operator grants it with `ntm approve <id>`.", "The requester, or anyone in its pane, SLB session or Agent Mail identity, is refused."],
  ["redo", "Re-run", "", "The original command finds the grant, bound to that exact reservation.", "If the reservation changed since, the grant fails as `target_changed`."],
  ["check", "Spent", "consumed", "The release runs once and the grant is used up.", "A grant denied or expired first stays that way."],
];

function policyFigure() {
  const first = explained[0]!;
  const o = first.output;
  const [cls, label] = P.verdict(o);
  const lists: [string, string, string][] = [
    ["block", "Blocked", "stops it, with the reason"],
    ["approve", "Needs approval", "stops it, flagged for approval"],
    ["allow", "Explicitly allowed", "the safe forms, checked first"],
  ];
  const hits = new Set(first.output.parts.map((p) => p.rule));
  let n = 0;
  const rulebook = lists
    .map(([a, label, what]) => {
      const rows = facts.policy.rules
        .map((r, i) => [r, i] as const)
        .filter(([r]) => r.action === a)
        .map(([r, i]) => `<li data-rule="${i}"${i === first.output.rule_index ? ' data-hit="win"' : hits.has(i) ? ' data-hit="also"' : ""}><span class="rb-n">${String(++n).padStart(2, "0")}</span>${escape(r.reason)}${r.slb ? ' <small class="rb-slb">SLB</small>' : ""}</li>`)
        .join("");
      return `<div class="rb-col ${a}"><p class="micro"><i></i>${label} <b>${count(a)}</b></p><p class="rb-what">${what}</p><ol>${rows}</ol></div>`;
    })
    .join("");
  return figure({
    name: "policy",
    todo: "Chain commands, hide one in $(…), and watch the policy take it apart",
    kind: "live",
    source: ["policy"],
    body: `<div class="policy pz">
<div class="presets" role="group" aria-label="Example commands">${PICKS.map((k, i) => `<button type="button" class="chip" data-x="${k}" aria-pressed="${i === 0}">${escape(explained[i]!.label)}</button>`).join("")}</div>
<label class="cmd-input"><span class="prompt" aria-hidden="true">$</span><input type="text" spellcheck="false" autocomplete="off" autocapitalize="off" aria-label="Shell command" value="${escape(first.input.command)}" data-cmd></label>
<div class="pz-grid">
<div class="pz-parts"><div class="pz-head"><p class="micro">Taken apart into <b data-count>${P.counted(o)}</b>, each checked</p>${timing("internal/policy")}</div><ol class="pp-list" data-parts aria-live="polite">${P.pieces(o)}</ol></div>
<div class="policy-out pz-out" aria-live="polite"><p class="micro">The strictest piece wins</p><p class="verdict-big ${cls}" data-verdict>${label}</p><p class="verdict-reason" data-reason>${escape(P.reason(o))}</p><p class="pz-why" data-why>${P.why(o, facts.policy.rules.length)}</p></div>
</div>
<div class="rulebook"><p class="micro rb-title">The default rulebook · ${facts.policy.rules.length} rules, the one that fired lit</p><div class="rb-cols">${rulebook}</div></div>
${foot({ tab: ["policy", `All ${spell(presets.policy.length)} examples in the live console`] })}
</div>${embed("explain", explained)}`,
    note: "Allowed forms are checked first, piece by piece, then blocked, then approval-required; a piece that runs a substitution never counts as safe. Tune the rules per user or project with `ntm policy edit`.",
  });
}

function lanes() {
  // A picked line shows the list or checkbox marks NTM strips dimmed, and the command dcg sees bright.
  const lines = facts.dcg.lines
    .map((l) => {
      if (!l.command) return `<li><code>${escape(l.text)}</code></li>`;
      const at = l.text.lastIndexOf(l.command);
      const mark = at > 0 ? `<span class="ln-mark">${escape(l.text.slice(0, at))}</span>` : "";
      return `<li class="hit"><code>${mark}${escape(at >= 0 ? l.command : l.text)}</code><span class="ln-to">${icon("shield")}to dcg</span></li>`;
    })
    .join("");
  const node = (ico: keyof typeof ICONS, title: string, sub: string, cls = "") => `<div class="ln-node ${cls}"><span class="ln-ico">${icon(ico)}</span><b>${title}</b><small>${sub}</small></div>`;
  const arrow = (label: string) => `<div class="ln-arrow" aria-hidden="true"><span>${escape(label)}</span></div>`;
  return `<div class="lanes reveal">
<article class="lane cc"><header class="ln-head"><p class="micro">Lane 1 · Claude Code</p><h4>A hook on every command it runs</h4></header>
<div class="ln-track">${node("robot", "Claude Code agent", "any permission mode")}${arrow("Bash tool call")}${node("shield", "PreToolUse hook", "<code>ntm safety claude-hook</code>", "guard")}${arrow("allowed")}${node("terminal", "Shell", "the command runs")}</div>
<ul class="keeps" aria-label="What lane 1 guarantees"><li>On by default for every Claude agent NTM launches</li><li>Runs under <code>--dangerously-skip-permissions</code> too</li><li>Exit 2 refuses the call, with the rule’s reason</li><li>dcg joins as a second hook when it’s on</li></ul></article>
<article class="lane other"><header class="ln-head"><p class="micro">Lane 2 · Codex, Gemini and every other pane</p><h4>dcg on every line NTM sends</h4></header>
<div class="ln-track">${node("send", "A prompt", "<code>ntm send</code>, <code>--robot-send</code>, REST")}${arrow("command lines")}${node("shield", "dcg", "checks each one", "guard")}${arrow("clean")}${node("panes", "The pane", "the prompt goes in")}</div>
<div class="ln-prompt"><p class="micro">One prompt to a Codex pane, and the lines NTM picks out of it</p><ol class="ln-lines">${lines}</ol><p class="ln-note">Lines that start with <code>git</code>, <code>rm</code>, <code>mv</code>, <code>chmod</code>, <code>kubectl</code>, <code>terraform</code> and the like, or that chain with <code>&amp;&amp;</code>, <code>;</code> or <code>|</code>, or carry <code>--force</code>, <code>--hard</code> or <code>-rf</code>. Picked out by NTM’s own send path when this page was built.</p></div>
<ul class="keeps" aria-label="What lane 2 guarantees"><li>Switch it on with <code>integrations.dcg.enabled</code></li><li>One blocked line refuses the whole send</li><li>Each block lands in dcg’s audit log</li></ul></article>
</div>`;
}

export function renderProtect() {
  return (
    chapterOpen(protect) +
    section({
      id: "policy",
      eyebrow: "ntm safety check",
      title: "A command is only as safe as *its worst piece*.",
      guide: {
        see: "NTM’s `internal/policy` taking a command apart the way its hook does: on `&&`, `;`, `|` and newlines, past comments, and inside `$(…)` and backticks.",
        try: "Chain a few commands, or bury a hard reset inside a substitution. Watch which pieces it finds and which of the rules fires.",
        why: "Each piece gets its own verdict and the strictest one wins, so a safe-looking prefix can’t carry a destructive command through.",
      },
      more: ["Read policy.go", blob("internal/policy/policy.go")],
      body: policyFigure(),
    }) +
    section({
      id: "lanes",
      eyebrow: "Claude Code hook · dcg",
      title: "Every lane into a shell has *a guard*.",
      kicker:
        "Claude Code runs commands itself, so NTM gives it a hook. Other agents run what they’re told, so with [[dcg]] switched on NTM checks the command lines in each prompt before it sends them.",
      more: ["Read the send-side check", blob("internal/cli/send.go")],
      body: lanes(),
    }) +
    section({
      id: "approvals",
      eyebrow: "ntm approve",
      title: "Some actions need a *second person*.",
      kicker:
        "Force-releasing another agent’s reservation files an approval request. Someone else must grant it, and the grant is spent on exactly one run.",
      body: `<ol class="flow reveal">${FLOW.map(
        ([ico, name, state, what, guard], i) =>
          `<li class="fl"><div class="fl-head"><span class="fl-ico">${icon(ico)}</span><span class="fl-n">0${i + 1}</span><b>${escape(name)}</b>${state ? `<code class="fl-state">${state}</code>` : ""}</div><p>${copy(what)}</p><p class="fl-guard">${icon("shield")}<span><b>Guard</b>${copy(guard)}</span></p></li>`,
      ).join("")}</ol>
<ul class="keeps fl-foot reveal" aria-label="Guarantees"><li>A denial that lands first always wins</li><li>A grant NTM can’t confirm as spent reports <code>consumption_unknown</code> and holds for your check</li><li><code>ntm policy automation --force-release</code>: <code>never</code>, <code>approval</code> (default) or <code>auto</code></li></ul>`,
    }) +
    chapterClose
  );
}
