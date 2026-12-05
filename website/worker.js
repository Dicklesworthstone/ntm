// Runs before the static assets: one canonical host, and the right type for the engine.
export default {
  async fetch(request, env) {
    const url = new URL(request.url);
    if (url.hostname === "www.ntm-tool.com") {
      url.hostname = "ntm-tool.com";
      return Response.redirect(url.href, 308);
    }
    const response = await env.ASSETS.fetch(request);
    if (url.pathname.endsWith(".wasm") && response.ok) {
      // Streaming compilation needs application/wasm; the engine's name carries its content hash.
      const typed = new Response(response.body, response);
      typed.headers.set("Content-Type", "application/wasm");
      typed.headers.set("Cache-Control", "public, max-age=31536000, immutable");
      return typed;
    }
    return response;
  },
};
