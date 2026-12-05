/** What each of the parser's recommendations (internal/agent/types.go) means for the pane. Shared by the build and the page. */
export const RECOMMEND: Record<string, string> = {
  DO_NOT_INTERRUPT: "The agent is producing work. NTM won’t type into this pane, restart it or rotate it while it does.",
  SAFE_TO_RESTART: "The agent is waiting for input. It can take new work, a restart or a rotation.",
  CONTEXT_LOW_CONTINUE: "Working, but low on context: let it finish, then compact or rotate.",
  RATE_LIMITED_WAIT: "Out of quota. Wait for the reset, or switch the account if CAAM is set up.",
  ERROR_STATE: "The last turn failed. Assignment won’t give this pane new work until it recovers.",
  UNKNOWN: "Not enough on screen to be sure, so NTM treats the pane cautiously.",
};
