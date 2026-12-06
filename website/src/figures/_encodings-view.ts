/**
 * How the Automate chapter's encodings figure draws one --robot-snapshot three ways: its JSON, the TOON the engine
 * makes of it, and the markdown --robot-markdown renders, each with its tokens and a bar against the JSON. Printed
 * at build by src/chapters/automate.ts and redrawn in the browser by figures/encodings.ts.
 */
export interface Snapshot {
  file: string;
  sessions: number;
  agents: number;
  json: string;
  toon: string;
  markdown: string;
  json_tokens: number;
  toon_tokens: number;
  markdown_tokens: number;
}

const esc = (s: string) => s.replaceAll("&", "&amp;").replaceAll("<", "&lt;").replaceAll(">", "&gt;");
export const n = (v: number) => v.toLocaleString("en-US");
export const saved = (part: number, whole: number) => Math.round((1 - part / whole) * 100);

/** One column's readout: tokens, the share saved against JSON, and a bar as long as its share of JSON's tokens. */
export function meter(tokens: number, json: number) {
  const s = saved(tokens, json);
  return `<p class="ez-num"><b>${n(tokens)}</b><span>tokens</span>${tokens === json ? "" : `<em>−${s}%</em>`}</p><i class="ez-bar"><i style="transform:scaleX(${(tokens / json).toFixed(4)})"></i></i>`;
}
export const text = (s: string) => esc(s);
export const label = (s: Pick<Snapshot, "sessions" | "agents">) => `${s.sessions} ${s.sessions === 1 ? "session" : "sessions"} · ${s.agents} agents`;
