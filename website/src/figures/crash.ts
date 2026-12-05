import { $, calm, esc, segmented } from "./lib";

/**
 * Receipts and resume, following internal/pipeline: each step records its intent before its
 * side effect, and `--mode=continue` reuses settled results, resumes what it can prove, and stops
 * on what it cannot.
 */
type Kind = "prompt" | "command" | "mail";
interface Step {
  id: string;
  kind: Kind;
  what: string;
  phases: string[];
}
const STEPS: Step[] = [
  { id: "plan", kind: "prompt", what: "cc_1: “Write a plan for payouts”", phases: ["recorded as sending", "submitted", "response saved"] },
  { id: "migrate", kind: "command", what: "go run ./cmd/migrate", phases: ["launch recorded", "running", "exit 0, settled"] },
  { id: "implement", kind: "prompt", what: "cc_2: “Implement the handlers”", phases: ["recorded as sending", "submitted", "response saved"] },
  { id: "review", kind: "prompt", what: "cod_1: “Review the diff”", phases: ["recorded as sending", "submitted", "response saved"] },
  { id: "notify", kind: "mail", what: "mail_send to thread FEAT-123", phases: ["recorded as sending", "delivered"] },
];

type Verdict = ["keep" | "run" | "watch" | "stop", string];

/** What `ntm pipeline resume --mode=continue` does with a step interrupted at a given phase. */
function ntmResume(step: Step, phase: number, done: boolean): Verdict {
  if (done) return ["keep", "Finished before the crash. Its saved output is reused; it does not run again."];
  if (phase < 0) return ["run", "Never started. Runs normally."];
  if (phase === step.phases.length - 1)
    return ["keep", step.kind === "command" ? "The receipt shows the process group settled with exit 0. Resume uses that result and does not run the command again." : "The outcome was saved before the step itself was marked finished. Resume restores it from the receipt without repeating anything."];
  if (step.kind === "prompt") {
    if (phase === 0)
      return ["stop", "The receipt says <code>sending</code> and nothing confirmed submission, so the agent may or may not have the prompt. Resume refuses to send it again. Check the pane, then record what you saw with <code>ntm pipeline recover … --step-id " + step.id + " --accept-delivery</code>; resume then collects the response without resending."];
    return ["watch", "The prompt was confirmed submitted. Resume goes back to the same tmux host and physical pane and keeps collecting the response. Nothing is resent."];
  }
  if (step.kind === "command")
    return ["stop", "The launch was recorded and nobody saw the process group finish. The receipt is unresolved, so resume will not start the command again. Verify it and its children finished, then supply the exit code and output with <code>--accept-command</code>."];
  if (phase === 0) return ["stop", "The message may have reached the thread. Resume refuses to post it again; read the inbox before choosing <code>--mode=restart-failed</code>."];
  return ["keep", "Delivered, and the receipt says so. Its output is restored without sending again."];
}

/** What a loop that reruns from the first unfinished step would do. */
function loopResume(step: Step, phase: number, done: boolean): Verdict {
  if (done) return ["keep", "Finished; the loop skips it, if it kept track."];
  if (phase < 0) return ["run", "Runs."];
  if (step.kind === "prompt") return ["stop", "Sends the prompt again. The agent may now have it twice, and two replies to reconcile."];
  if (step.kind === "command") return ["stop", "Starts the migration again, possibly while the first run is still going."];
  return ["stop", "Posts the message again. The thread may get a duplicate."];
}

export default function mount(root: HTMLElement) {
  const pipe = $("[data-pipe]", root);
  const report = $("[data-report]", root);
  const run = $<HTMLButtonElement>('[data-act="run"]', root);
  const crash = $<HTMLButtonElement>('[data-act="crash"]', root);
  const resume = $<HTMLButtonElement>('[data-act="resume"]', root);
  let who = "ntm";
  let cur = -1; // step index in flight
  let phase = -1;
  let done = 0; // steps finished
  let timer = 0;
  let crashed = false;
  let resumed = false;

  function draw() {
    pipe.innerHTML = STEPS.map((s, i) => {
      const state = i < done ? "done" : i === cur ? (crashed ? "crashed" : "live") : "todo";
      const p = i < done ? s.phases.length - 1 : i === cur ? phase : -1;
      return `<li class="pstep ${state}"><div class="ph"><span class="sid">${s.id}</span><span class="kind">${s.kind}</span></div><p class="what">${esc(s.what)}</p><ol class="phases">${s.phases
        .map((ph, k) => `<li class="${k < p || (k === p && state === "done") ? "past" : k === p ? "now" : ""}">${esc(ph)}</li>`)
        .join("")}</ol></li>`;
    }).join("");
    if (!crashed) {
      report.innerHTML = cur < 0 && done === 0 ? `<p class="hint">Press Run, then Crash now whenever you like.</p>` : done === STEPS.length ? `<p class="hint ok-text">The run finished without a crash. Press Run to try again.</p>` : `<p class="hint">Running ${STEPS[cur]?.id ?? ""}: ${esc(STEPS[cur]?.phases[phase] ?? "")}.</p>`;
      return;
    }
    if (!resumed) {
      report.innerHTML = `<p class="hint no-text">Crashed during <b>${STEPS[cur]!.id}</b> (${esc(STEPS[cur]!.phases[phase]!)}). Press Resume.</p>`;
      return;
    }
    const fn = who === "ntm" ? ntmResume : loopResume;
    report.innerHTML = `<p class="micro">${who === "ntm" ? "ntm pipeline resume run-… --mode=continue" : "while ! ./pipeline.sh; do sleep 5; done"}</p><ul class="verdicts">${STEPS.map((s, i) => {
      const [v, text] = fn(s, i === cur ? phase : -1, i < done);
      return `<li class="${v}"><b>${s.id}</b><span class="vtag">${{ keep: "kept", run: "runs", watch: "resumes watching", stop: who === "ntm" ? "waits for you" : "repeats" }[v]}</span><p>${text}</p></li>`;
    }).join("")}</ul>`;
  }

  function tick() {
    if (cur < 0) {
      cur = 0;
      phase = 0;
    } else if (phase < STEPS[cur]!.phases.length - 1) phase++;
    else {
      done++;
      if (done === STEPS.length) {
        clearInterval(timer);
        cur = -1;
        crash.disabled = true;
        run.disabled = false;
        draw();
        return;
      }
      cur++;
      phase = 0;
    }
    draw();
  }

  run.addEventListener("click", () => {
    cur = -1;
    phase = -1;
    done = 0;
    crashed = false;
    resumed = false;
    run.disabled = true;
    crash.disabled = false;
    resume.disabled = true;
    clearInterval(timer);
    timer = window.setInterval(tick, calm ? 1100 : 650);
    tick();
  });
  crash.addEventListener("click", () => {
    clearInterval(timer);
    crashed = true;
    crash.disabled = true;
    resume.disabled = false;
    draw();
  });
  resume.addEventListener("click", () => {
    resumed = true;
    resume.disabled = true;
    run.disabled = false;
    draw();
  });
  segmented(root, "who", (v) => {
    who = v;
    draw();
  });
  draw();
}
