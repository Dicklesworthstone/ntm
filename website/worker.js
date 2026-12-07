// Runs before the static assets: one canonical host, and the right type and encoding for the engine.
export default {
  async fetch(request, env) {
    const url = new URL(request.url);
    if (url.hostname === "www.ntm-tool.com") {
      url.hostname = "ntm-tool.com";
      return Response.redirect(url.href, 308);
    }
    if (url.pathname.endsWith(".wasm")) {
      // The build stores the engine brotli-compressed at the highest setting beside it (.wasm.br), a quarter smaller
      // than the edge's own on-the-fly compression; a browser that takes br gets those bytes as they are.
      if (/\bbr\b/.test(request.headers.get("Accept-Encoding") ?? "")) {
        const packed = await env.ASSETS.fetch(new Request(`${url.origin}${url.pathname}.br`, request));
        if (packed.ok || packed.status === 304) return engine(packed, "br");
      }
      const response = await env.ASSETS.fetch(request);
      return response.ok ? engine(response) : response;
    }
    return env.ASSETS.fetch(request);
  },
};

// Streaming compilation needs application/wasm; the engine's name carries its content hash. A body that is already
// compressed must be sent with encodeBody "manual" (set only here, at construction), or the runtime compresses it again.
function engine(response, encoding) {
  const headers = new Headers(response.headers);
  headers.set("Content-Type", "application/wasm");
  headers.set("Cache-Control", "public, max-age=31536000, immutable");
  if (encoding) {
    headers.set("Content-Encoding", encoding);
    headers.append("Vary", "Accept-Encoding");
  }
  return new Response(response.body, { status: response.status, statusText: response.statusText, headers, encodeBody: encoding ? "manual" : "automatic" });
}
