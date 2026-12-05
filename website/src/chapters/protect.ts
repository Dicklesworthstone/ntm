import { facts, presets } from "../data";
import { blob } from "../site";
import { chapterClose, chapterOpen, copy, embed, escape, figure, icon, section, type Chapter, type ICONS } from "../parts";

export const protect: Chapter = {
  id: "protect",
  number: "05",
  label: "Safety",
  short: "Protect",
  icon: "shield",
  colour: "#f38ba8",
  title: "Destructive commands *stop at the hook*.",
  thesis:
    "Every Claude Code agent NTM launches checks each shell command against NTM’s policy before it runs, even under `--dangerously-skip-permissions`, and a `git reset --hard` hidden in `$(…)` is caught like the plain one.",
  sections: [
    ["policy", "Try a command"],
    ["approvals", "Two-person approvals"],
  ],
  blurb: "NTM puts a policy hook in front of every Claude Code agent's shell commands, blocking hard resets, force pushes and recursive deletes even when they are chained or hidden in substitutions.",
  facts: [
    [String(facts.policy.rules.filter((r) => r.action === "block").length), "command patterns blocked by default"],
    [String(facts.policy.rules.filter((r) => r.action === "approve").length), "that need approval first"],
    [String(facts.policy.rules.filter((r) => r.action === "allow").length), "safe forms explicitly allowed"],
    ["2", "people to take a lease from another agent"],
  ],
};

const ACTION: Record<string, [string, string]> = {
  block: ["block", "Blocked"],
  approve: ["approve", "Needs approval"],
  allow: ["allow", "Allowed"],
};

/** A force-release, step by step: icon, step, the approval's state, what happens, and what stops it. */
const FLOW: [icon: keyof typeof ICONS, name: string, state: string, what: string, no: string][] = [
  ["lock", "Request", "pending", "An agent asks to force-release another agent’s reservation. Nothing is released yet.", "Policy `never` refuses it outright."],
  ["user", "Approve", "approved", "A different operator grants it with `ntm approve <id>`.", "The requester, or anyone in its pane, SLB session or Agent Mail identity: refused."],
  ["redo", "Re-run", "", "The original command finds the grant, bound to that exact reservation.", "The reservation changed since: `target_changed`."],
  ["check", "Spent", "consumed", "The release runs once and the grant is used up.", "Denied or expired first: it stays that way."],
];

export function renderProtect() {
  const first = facts.policy.verdicts[1]!;
  const blocked = facts.policy.rules.filter((r) => r.action === "block");
  const approve = facts.policy.rules.filter((r) => r.action === "approve");
  const allowed = facts.policy.rules.filter((r) => r.action === "allow");
  const list = (rs: { reason: string }[]) => rs.map((r) => `<li>${escape(r.reason)}</li>`).join("");
  return (
    chapterOpen(protect) +
    section({
      id: "policy",
      eyebrow: "ntm safety check",
      title: "Type what an agent might run. *NTM’s policy decides here.*",
      kicker:
        "NTM’s own `internal/policy` package and default rules, compiled to WebAssembly and running in this tab: the check `ntm safety check` and the Claude Code hook both run. Try hiding a dangerous command behind a safe one.",
      more: ["Read policy.go", blob("internal/policy/policy.go")],
      body: figure({
        name: "policy",
        todo: "Pick an example or type your own command",
        kind: "live",
        source: ["policy"],
        room: [1140, 720, 600],
        body: `<div class="policy">
<div class="presets" role="group" aria-label="Example commands">${presets.policy.map((p, i) => `<button type="button" class="tag" data-i="${i}" aria-pressed="${i === 1}">${escape(p.label)}</button>`).join("")}</div>
<label class="cmd-input"><span class="prompt" aria-hidden="true">$</span><input type="text" spellcheck="false" autocomplete="off" autocapitalize="off" aria-label="Shell command" value="${escape(first.command)}" data-cmd></label>
<div class="policy-out" aria-live="polite"><p class="verdict-big ${ACTION[first.action]![0]}" data-verdict>${ACTION[first.action]![1]}</p><p class="verdict-reason" data-reason>${escape(first.reason ?? "No rule matched, so the command runs.")}</p><p class="engine-line" data-engine>Verdict computed by internal/policy when this page was built</p></div>
<div class="rules"><div><p class="micro">Blocked by default</p><ul class="rule-list block">${list(blocked)}</ul></div><div><p class="micro">Need approval</p><ul class="rule-list approve">${list(approve)}</ul></div><div><p class="micro">Explicitly allowed</p><ul class="rule-list allow">${list(allowed)}</ul></div></div>
</div>${embed("verdicts", facts.policy.verdicts)}`,
        note: "The default rules, as `policy.DefaultPolicy()` defines them; `ntm policy edit` changes them per user or project. In a pane, a command needing approval is refused with the reason rather than queued. Other agents: with `[integrations.dcg] enabled = true`, NTM also checks command lines it sends to Codex, Gemini and other panes, but it can’t intercept commands those agents decide to run themselves.",
      }),
    }) +
    section({
      id: "approvals",
      eyebrow: "ntm approve",
      title: "Some actions need *a second person*.",
      kicker:
        "Force-releasing another agent’s reservation files an approval request instead of running. Someone else must grant it, and the approval is spent on exactly one run.",
      body: `<ol class="flow reveal">${FLOW.map(
        ([ico, name, state, what, no], i) =>
          `<li class="fl"><div class="fl-head"><span class="fl-ico">${icon(ico)}</span><span class="fl-n">0${i + 1}</span><b>${escape(name)}</b>${state ? `<code class="fl-state">${state}</code>` : ""}</div><p>${copy(what)}</p><p class="fl-no">${icon("cross")}<span>${copy(no)}</span></p></li>`,
      ).join("")}</ol>
<p class="fl-foot reveal">Every change of state is a guarded SQLite update, so a denial that lands first is never overwritten, and a crash mid-release reports <code>consumption_unknown</code> instead of releasing twice. <code>ntm policy automation --force-release</code> chooses <code>never</code>, <code>approval</code> (the default) or <code>auto</code>.</p>`,
    }) +
    chapterClose
  );
}
