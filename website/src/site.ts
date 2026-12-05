/** Addresses and escaping, with no imports, so that every other module can depend on them. */
export const origin = "https://ntm-tool.com";
/** Where this build is served. Link previews are fetched from here; the canonical address is always `origin`. */
export const host = process.env.SITE_ORIGIN?.replace(/\/$/, "") || origin;
export const repo = "https://github.com/Dicklesworthstone/ntm";
export const readmeUrl = `${repo}#readme`;
export const blob = (path: string) => `${repo}/blob/main/${path}`;
export const tree = (path: string) => `${repo}/tree/main/${path}`;
export const escape = (s: string) =>
  s.replaceAll("&", "&amp;").replaceAll("<", "&lt;").replaceAll(">", "&gt;").replaceAll('"', "&quot;");

export { words } from "./words";
