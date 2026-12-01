/**
 * API Client Tests
 *
 * Smoke tests for the API client configuration.
 */

import { describe, it, expect, beforeEach, afterEach, vi } from "vitest";

// Mock localStorage
const localStorageMock = {
  store: {} as Record<string, string>,
  getItem(key: string) {
    return this.store[key] || null;
  },
  setItem(key: string, value: string) {
    this.store[key] = value;
  },
  removeItem(key: string) {
    delete this.store[key];
  },
  clear() {
    this.store = {};
  },
};

Object.defineProperty(global, "localStorage", {
  value: localStorageMock,
});

// Import after mocking
import {
  ApiError,
  apiFetch,
  apiFetchText,
  browserNavigation,
  checkConnection,
  clearConnectionConfig,
  createNtmClient,
  extractKernelPathParams,
  getBaseUrl,
  getConnectionConfig,
  resetClient,
  resolveKernelRESTPath,
  saveConnectionConfig,
  typedGet,
  typedPost,
} from "../lib/api/client";

describe("API Client", () => {
  beforeEach(() => {
    localStorageMock.clear();
  });

  afterEach(() => {
    localStorageMock.clear();
  });

  describe("getConnectionConfig", () => {
    it("returns null when no config is stored", () => {
      const config = getConnectionConfig();
      expect(config).toBeNull();
    });

    it("returns stored config", () => {
      const config = { baseUrl: "http://localhost:9000", authToken: "test-token" };
      localStorageMock.setItem("ntm-connection", JSON.stringify(config));

      const result = getConnectionConfig();
      expect(result).toEqual(config);
    });

    it("normalizes trailing slashes in stored config", () => {
      localStorageMock.setItem(
        "ntm-connection",
        JSON.stringify({ baseUrl: "http://localhost:9000///", authToken: "test-token" })
      );

      const result = getConnectionConfig();
      expect(result).toEqual({
        baseUrl: "http://localhost:9000",
        authToken: "test-token",
      });
    });

    it("returns null for invalid JSON", () => {
      localStorageMock.setItem("ntm-connection", "invalid-json");

      const result = getConnectionConfig();
      expect(result).toBeNull();
    });
  });

  describe("saveConnectionConfig", () => {
    it("saves config to localStorage", () => {
      const config = { baseUrl: "http://test:8080" };
      saveConnectionConfig(config);

      const stored = JSON.parse(localStorageMock.getItem("ntm-connection") || "{}");
      expect(stored.baseUrl).toBe("http://test:8080");
    });

    it("saves config with auth token", () => {
      const config = { baseUrl: "http://test:8080", authToken: "my-token" };
      saveConnectionConfig(config);

      const stored = JSON.parse(localStorageMock.getItem("ntm-connection") || "{}");
      expect(stored.authToken).toBe("my-token");
    });

    it("normalizes trailing slashes before saving", () => {
      saveConnectionConfig({ baseUrl: "http://test:8080///", authToken: "my-token" });

      const stored = JSON.parse(localStorageMock.getItem("ntm-connection") || "{}");
      expect(stored.baseUrl).toBe("http://test:8080");
    });
  });

  describe("getBaseUrl", () => {
    it("returns a normalized stored base URL", () => {
      localStorageMock.setItem(
        "ntm-connection",
        JSON.stringify({ baseUrl: "http://localhost:7337///" })
      );

      expect(getBaseUrl()).toBe("http://localhost:7337");
    });

    it("falls back to the default URL for slash-only input", () => {
      localStorageMock.setItem(
        "ntm-connection",
        JSON.stringify({ baseUrl: "///" })
      );

      expect(getBaseUrl()).toBe("http://localhost:7337");
    });
  });

  describe("clearConnectionConfig", () => {
    it("removes config from localStorage", () => {
      localStorageMock.setItem("ntm-connection", '{"baseUrl":"http://test"}');
      clearConnectionConfig();

      expect(localStorageMock.getItem("ntm-connection")).toBeNull();
    });
  });

  describe("apiFetch & 401 /connect redirect", () => {
    afterEach(() => {
      resetClient();
      vi.restoreAllMocks();
      vi.unstubAllGlobals();
    });

    it("sends Authorization Bearer header and returns parsed envelope", async () => {
      saveConnectionConfig({
        baseUrl: "http://localhost:7337",
        authToken: "secret-bearer-123",
      });
      const fetchSpy = vi.fn(async () =>
        new Response(JSON.stringify({ success: true, sessions: [] }), {
          status: 200,
          headers: { "Content-Type": "application/json" },
        })
      );
      vi.stubGlobal("fetch", fetchSpy);

      const data = await apiFetch<{ success: boolean; sessions: unknown[] }>(
        "/api/v1/sessions"
      );

      expect(data.success).toBe(true);
      expect(fetchSpy).toHaveBeenCalledTimes(1);
      const [url, init] = fetchSpy.mock.calls[0] as unknown as [string, RequestInit];
      expect(url).toBe("http://localhost:7337/api/v1/sessions");
      expect((init.headers as Record<string, string>).Authorization).toBe(
        "Bearer secret-bearer-123"
      );
    });

    it("redirects cleanly to /connect on 401 when on a dashboard route", async () => {
      saveConnectionConfig({
        baseUrl: "http://localhost:7337",
        authToken: "expired-token",
      });
      vi.spyOn(browserNavigation, "getPathname").mockReturnValue("/sessions");
      const redirectSpy = vi
        .spyOn(browserNavigation, "redirect")
        .mockImplementation(() => {});

      vi.stubGlobal(
        "fetch",
        vi.fn(async () =>
          new Response(
            JSON.stringify({
              success: false,
              error: "Unauthorized",
              error_code: "UNAUTHORIZED",
            }),
            { status: 401, headers: { "Content-Type": "application/json" } }
          )
        )
      );

      await expect(apiFetch("/api/v1/sessions")).rejects.toBeInstanceOf(ApiError);
      expect(redirectSpy).toHaveBeenCalledTimes(1);
      expect(redirectSpy).toHaveBeenCalledWith("/connect");
    });

    it("does NOT redirect on 401 when already on /connect or /connect/ (prevents reload loops)", async () => {
      saveConnectionConfig({
        baseUrl: "http://localhost:7337",
        authToken: "bad-token",
      });
      const redirectSpy = vi
        .spyOn(browserNavigation, "redirect")
        .mockImplementation(() => {});
      const pathnameSpy = vi
        .spyOn(browserNavigation, "getPathname")
        .mockReturnValue("/connect");

      vi.stubGlobal(
        "fetch",
        vi.fn(async () =>
          new Response(JSON.stringify({ success: false, error: "Unauthorized" }), {
            status: 401,
            headers: { "Content-Type": "application/json" },
          })
        )
      );

      await expect(apiFetch("/api/v1/health")).rejects.toBeInstanceOf(ApiError);
      expect(redirectSpy).not.toHaveBeenCalled();

      pathnameSpy.mockReturnValue("/connect/");
      resetClient();
      const conn = await checkConnection();
      expect(conn.ok).toBe(false);
      expect(redirectSpy).not.toHaveBeenCalled();
    });

    it("apiFetchText sends Bearer auth, returns plain text, and redirects on 401", async () => {
      saveConnectionConfig({
        baseUrl: "http://127.0.0.1:8443",
        authToken: "tok-text-42",
      });
      const fetchSpy = vi.fn(async () =>
        new Response("metric_total 42\n", {
          status: 200,
          headers: { "Content-Type": "text/plain" },
        })
      );
      vi.stubGlobal("fetch", fetchSpy);

      const text = await apiFetchText("/api/v1/metrics/export?format=prometheus");
      expect(text).toBe("metric_total 42\n");
      const [url, init] = fetchSpy.mock.calls[0] as unknown as [string, RequestInit];
      expect(url).toBe("http://127.0.0.1:8443/api/v1/metrics/export?format=prometheus");
      expect((init.headers as Record<string, string>).Authorization).toBe("Bearer tok-text-42");

      vi.spyOn(browserNavigation, "getPathname").mockReturnValue("/analytics");
      const redirectSpy = vi.spyOn(browserNavigation, "redirect").mockImplementation(() => {});
      vi.stubGlobal(
        "fetch",
        vi.fn(async () => new Response("Unauthorized", { status: 401 }))
      );
      await expect(apiFetchText("/api/v1/metrics/export?format=csv")).rejects.toBeInstanceOf(
        ApiError
      );
      expect(redirectSpy).toHaveBeenCalledWith("/connect");
    });
  });

  describe("kernel REST path normalization and parameter interpolation", () => {
    it("extracts unique path parameters in order", () => {
      expect(extractKernelPathParams("/sessions")).toEqual([]);
      expect(extractKernelPathParams("/sessions/{sessionId}/events")).toEqual([
        "sessionId",
      ]);
      expect(
        extractKernelPathParams(
          "/sessions/{sessionId}/panes/{paneIdx}/repeat/{sessionId}"
        )
      ).toEqual(["sessionId", "paneIdx"]);
    });

    it("normalizes relative kernel paths under /api/v1 and preserves /api/* paths", () => {
      expect(resolveKernelRESTPath("/sessions")).toBe("/api/v1/sessions");
      expect(resolveKernelRESTPath("deps")).toBe("/api/v1/deps");
      expect(resolveKernelRESTPath("/version")).toBe("/api/v1/version");
      expect(resolveKernelRESTPath("/api/v1/sessions")).toBe("/api/v1/sessions");
      expect(resolveKernelRESTPath("/api/kernel/commands")).toBe(
        "/api/kernel/commands"
      );
    });

    it("interpolates path parameters using encodeURIComponent", () => {
      expect(
        resolveKernelRESTPath("/sessions/{sessionId}/events", {
          sessionId: "my/proj#1",
        })
      ).toBe("/api/v1/sessions/my%2Fproj%231/events");

      expect(
        resolveKernelRESTPath("/api/v1/sessions/{sessionId}/panes/{paneIdx}", {
          sessionId: "team alpha",
          paneIdx: "0",
        })
      ).toBe("/api/v1/sessions/team%20alpha/panes/0");
    });

    it("throws when a required path parameter is missing or blank", () => {
      expect(() =>
        resolveKernelRESTPath("/sessions/{sessionId}/events", {})
      ).toThrow("Missing required parameter: sessionId");
      expect(() =>
        resolveKernelRESTPath("/sessions/{sessionId}/events", {
          sessionId: "   ",
        })
      ).toThrow("Missing required parameter: sessionId");
    });
  });

  describe("typedGet & typedPost (openapi-fetch schema.d.ts contract)", () => {
    afterEach(() => {
      resetClient();
      vi.restoreAllMocks();
      vi.unstubAllGlobals();
    });

    it("executes schema-typed GET with Bearer auth and query params", async () => {
      saveConnectionConfig({
        baseUrl: "http://127.0.0.1:7337",
        authToken: "typed-tok-99",
      });
      const fetchSpy = vi.fn(async () =>
        new Response(
          JSON.stringify({
            success: true,
            action: "list",
            archived: true,
            sessions: [],
          }),
          { status: 200, headers: { "Content-Type": "application/json" } }
        )
      );
      vi.stubGlobal("fetch", fetchSpy);

      const data = await typedGet("/api/v1/saved-sessions", {
        params: { query: { archived: true } },
      });
      expect(data.action).toBe("list");
      expect(fetchSpy).toHaveBeenCalledTimes(1);
      const [url, init] = fetchSpy.mock.calls[0] as unknown as [string, RequestInit];
      expect(url).toBe("http://127.0.0.1:7337/api/v1/saved-sessions?archived=true");
      expect((init.headers as Record<string, string>).authorization).toBe(
        "Bearer typed-tok-99"
      );
    });

    it("executes schema-typed POST with path params, JSON body, and ApiError normalization", async () => {
      saveConnectionConfig({ baseUrl: "http://127.0.0.1:7337" });
      vi.stubGlobal(
        "fetch",
        vi.fn(async () =>
          new Response(
            JSON.stringify({
              success: true,
              action: "restore",
              name: "snap-1",
              session: "proj",
              launch: false,
            }),
            { status: 200, headers: { "Content-Type": "application/json" } }
          )
        )
      );

      const restored = await typedPost("/api/v1/saved-sessions/{name}/restore", {
        params: { path: { name: "snap-1" } },
        body: { target_name: "proj", force: false, launch: false },
      });
      expect(restored.session).toBe("proj");

      vi.stubGlobal(
        "fetch",
        vi.fn(async () =>
          new Response(
            JSON.stringify({
              success: false,
              error_code: "NOT_FOUND",
              error: "no saved session",
            }),
            { status: 404, headers: { "Content-Type": "application/json" } }
          )
        )
      );
      await expect(
        typedPost("/api/v1/saved-sessions/{name}/restore", {
          params: { path: { name: "missing" } },
          body: {},
        })
      ).rejects.toMatchObject({ status: 404, code: "NOT_FOUND" });
    });

    it("honors timeoutMs: null (disables default 15s timeout) and custom timeoutMs", async () => {
      saveConnectionConfig({ baseUrl: "http://127.0.0.1:7337" });
      const fetchSpy = vi.fn(async () =>
        new Response(JSON.stringify({ success: true }), {
          status: 200,
          headers: { "Content-Type": "application/json" },
        })
      );
      vi.stubGlobal("fetch", fetchSpy);

      await apiFetch("/api/v1/pipelines/exec", { method: "POST", timeoutMs: null });
      const [, nullInit] = fetchSpy.mock.calls[0] as unknown as [string, RequestInit];
      expect(nullInit.signal).toBeUndefined();

      await apiFetch("/api/v1/requests/req-1/wait", { method: "POST", timeoutMs: 45_000 });
      const [, customInit] = fetchSpy.mock.calls[1] as unknown as [string, RequestInit];
      expect(customInit.signal).toBeDefined();

      // Oversized timeoutMs must clamp safely without throwing RangeError.
      await apiFetch("/api/v1/requests/req-1/wait", { method: "POST", timeoutMs: 9e15 });
      expect(fetchSpy).toHaveBeenCalledTimes(3);
    });

    it("attaches a default AbortSignal.timeout on typedGet/createNtmClient and supports apiFetchText timeoutMs", async () => {
      saveConnectionConfig({ baseUrl: "http://127.0.0.1:7337" });
      const timeoutSpy = vi.spyOn(AbortSignal, "timeout");
      const fetchSpy = vi.fn(async () =>
        new Response(JSON.stringify({ success: true, status: "ok" }), {
          status: 200,
          headers: { "Content-Type": "application/json" },
        })
      );
      vi.stubGlobal("fetch", fetchSpy);

      await typedGet("/api/v1/health");
      expect(timeoutSpy).toHaveBeenCalledWith(15_000);
      const [, typedInit] = fetchSpy.mock.calls[0] as unknown as [string, RequestInit];
      expect(typedInit.signal).toBeInstanceOf(AbortSignal);

      // Caller-provided explicit AbortSignal must not trigger default AbortSignal.timeout.
      timeoutSpy.mockClear();
      const callerController = new AbortController();
      await typedGet("/api/v1/health", { signal: callerController.signal });
      expect(timeoutSpy).not.toHaveBeenCalled();

      // apiFetchText honors custom timeoutMs and null timeoutMs.
      timeoutSpy.mockClear();
      await apiFetchText("/api/v1/analytics?format=prometheus", { timeoutMs: 45_000 });
      expect(timeoutSpy).toHaveBeenCalledWith(45_000);
      timeoutSpy.mockClear();
      await apiFetchText("/api/v1/analytics?format=prometheus", { timeoutMs: null });
      expect(timeoutSpy).not.toHaveBeenCalled();

      // openapi-fetch onRequest middleware returning a standard new Request()
      // must remain compatible with TimeoutAwareRequest's instanceof check.
      const customClient = createNtmClient();
      customClient.use({
        onRequest({ request }) {
          return new Request(request.url, {
            method: request.method,
            headers: { "X-Custom-Middleware": "1" },
          });
        },
      });
      const res = await customClient.GET("/api/v1/health");
      expect(res.error).toBeUndefined();
      expect(res.data).toMatchObject({ status: "ok" });
    });
  });
});
