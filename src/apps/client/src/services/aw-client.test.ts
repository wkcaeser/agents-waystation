// Behavioural tests for the AW REST adapter.
//
// The realtime conversation channel moved to WTP v2 (`aw-v2-client.ts`); this
// suite covers the HTTP surface that remains: account/catalog reads, request
// governance (single-flight + TTL + one 401 refresh), archive pruning, the
// durable Host queue verbs and asset upload. The fake below is a miniature AW
// Server answering real HTTP routes through the client's own request code.

import { describe, expect, it, vi } from "vitest";
import {
  AW_AUTH_UNVERIFIED_CODE,
  AwAuthError,
  AwRequestError,
  createAwClient,
  type AwClient,
  type AwQueueContentBlock,
  type AwQueueSnapshot,
  type AwSessionRow,
} from "./aw-client";

const SESSION_ID = "sess-1";
const HOST_ID = "host-1";
const HARNESS_ID = "harness-dsh";

interface FakeResponse {
  status?: number;
  body?: unknown;
}

type RouteHandler = (init: RequestInit) => FakeResponse | Promise<FakeResponse>;

class FakeServer {
  /** Answer overrides keyed by "<METHOD> <path>" or bare path. */
  readonly routes = new Map<string, RouteHandler>();
  readonly requests: Array<{ path: string; method: string; search: string }> = [];
  sessions: unknown[] = [
    {
      id: SESSION_ID,
      hostId: HOST_ID,
      harnessId: HARNESS_ID,
      harnessKind: "dsh",
      title: "Fix the flaky test",
      cwd: "/work/repo",
      latestSeq: 7,
      lastReadSeq: 4,
      unread: true,
      archived: false,
      updatedAt: "2026-11-11T10:00:00Z",
      runtime: { state: "running", reason: "" },
    },
  ];
  hosts: unknown[] = [
    {
      id: HOST_ID,
      name: "WK-HOME",
      online: true,
      harnesses: [
        {
          id: HARNESS_ID,
          kind: "dsh",
          displayName: "DSH",
          enabled: true,
          capabilities: ["create", "send", "approve"],
        },
      ],
    },
  ];
  queue: AwQueueSnapshot = { sessionId: SESSION_ID, revision: 0, items: [] };

  fetch = async (input: RequestInfo | URL, init: RequestInit = {}): Promise<Response> => {
    const url = new URL(String(input), "http://localhost");
    const method = (init.method ?? "GET").toUpperCase();
    this.requests.push({ path: url.pathname, method, search: url.search });
    const override = this.routes.get(`${method} ${url.pathname}`) ?? this.routes.get(url.pathname);
    const response = override ? await override(init) : this.defaultRoute(method, url.pathname, init);
    const status = response.status ?? 200;
    const body = response.body === undefined ? "" : JSON.stringify(response.body);
    return new Response(body, { status, headers: { "content-type": "application/json" } });
  };

  private defaultRoute(method: string, path: string, init: RequestInit = {}): FakeResponse {
    if (method === "GET" && path === "/api/v1/auth/me") {
      return { body: { user: { id: "user-1", email: "wk@example.test", displayName: "WK" } } };
    }
    if (method === "GET" && path === "/api/v1/hosts") return { body: { hosts: this.hosts } };
    if (path === `/api/v1/hosts/${HOST_ID}` && (method === "PATCH" || method === "DELETE")) {
      if (method === "DELETE") this.hosts = this.hosts.filter((host) => (host as { id?: string }).id !== HOST_ID);
      return { body: { ok: true, uninstalled: method === "DELETE" } };
    }
    if (method === "GET" && path === "/api/v1/sessions") return { body: { sessions: this.sessions } };
    if (method === "POST" && path === "/api/v1/auth/refresh") return { body: { ok: true } };
    if (path === `/api/v1/sessions/${SESSION_ID}/queue`) {
      if (method === "GET") {
        return { body: { sessionId: SESSION_ID, revision: this.queue.revision, items: this.queue.items } };
      }
      if (method === "POST") {
        const input = JSON.parse(String(init.body ?? "{}")) as Record<string, unknown>;
        const item = {
          id: `q-${this.queue.items.length + 1}`,
          sessionId: SESSION_ID,
          position: this.queue.items.length + 1,
          placement: "next-turn",
          state: "queued",
          revision: 1,
          clientItemId: String(input.clientItemId ?? ""),
          content: (input.content ?? []) as AwQueueContentBlock[],
        };
        this.queue.items = [...this.queue.items, item];
        this.queue.revision += 1;
        return { status: 201, body: { item, revision: this.queue.revision } };
      }
    }
    const queueItem = path.match(/^\/api\/v1\/sessions\/sess-1\/queue\/([^/]+)(\/(retry|steer))?$/);
    if (queueItem) {
      const itemId = queueItem[1] ?? "";
      const action = queueItem[3];
      const current = this.queue.items.find((item) => item.id === itemId);
      if (method === "DELETE") {
        this.queue.items = this.queue.items.filter((item) => item.id !== itemId);
        this.queue.revision += 1;
        return { body: { revision: this.queue.revision } };
      }
      if (method === "PATCH") {
        return { body: { item: { id: itemId, revision: 2, state: "queued", content: [] }, revision: this.queue.revision + 1 } };
      }
      if (action === "steer" || action === "retry") {
        this.queue.revision += 1;
        return { status: 202, body: { commandId: "cmd-1", itemId, item: current } };
      }
    }
    if (method === "POST" && path === "/api/v1/assets") {
      return { status: 201, body: { id: "asset-1", url: "/api/v1/assets/asset-1?sig=x" } };
    }
    if (path.startsWith("/api/v1/sessions/") && (path.endsWith("/archive") || path.endsWith("/unarchive"))) {
      return { body: { ok: true } };
    }
    return { status: 404, body: { error: { code: "not_found", message: "not found" } } };
  }
}

function rig(): { server: FakeServer; client: AwClient } {
  const server = new FakeServer();
  const client = createAwClient({ fetchImpl: server.fetch });
  return { server, client };
}

describe("identity and list", () => {
  it("returns the signed-in account", async () => {
    const { client } = rig();
    await expect(client.me()).resolves.toMatchObject({ id: "user-1", email: "wk@example.test" });
  });

  it("reports the email verification state", async () => {
    const server = new FakeServer();
    server.routes.set("GET /api/v1/auth/me", () => ({
      body: { user: { id: "user-1", email: "wk@example.test", emailVerified: false } },
    }));
    const client = createAwClient({ fetchImpl: server.fetch });
    await expect(client.me()).resolves.toMatchObject({ id: "user-1", emailVerified: false });
  });

  it("re-sends the verification email", async () => {
    const server = new FakeServer();
    server.routes.set("POST /api/v1/auth/email/resend", () => ({
      status: 202,
      body: { ok: true, expiresIn: 86400, resendAfterSeconds: 60 },
    }));
    const client = createAwClient({ fetchImpl: server.fetch });
    await expect(client.resendEmailVerification?.()).resolves.toEqual({ expiresIn: 86400, resendAfterSeconds: 60 });
  });

  it("surfaces a verification resend rate limit as a typed error", async () => {
    const server = new FakeServer();
    server.routes.set("POST /api/v1/auth/email/resend", () => ({
      status: 429,
      body: { error: { code: "verification_rate_limited", message: "recently", retryable: true } },
    }));
    const client = createAwClient({ fetchImpl: server.fetch });
    await expect(client.resendEmailVerification?.()).rejects.toMatchObject({
      code: "verification_rate_limited",
      status: 429,
    });
  });

  it("maps sessions to rows with host, harness, cwd, runtime, unread and capabilities", async () => {
    const { client } = rig();
    const [row] = await client.listSessions();
    expect(row).toMatchObject({
      id: SESSION_ID,
      title: "Fix the flaky test",
      cwd: "/work/repo",
      harness: "dsh",
      host: HOST_ID,
      hostName: "WK-HOME",
      harnessId: HARNESS_ID,
      running: true,
      unread: 3,
      capabilities: { create: true, send: true, approve: true },
    });
    expect(row?.runtime).toBe("running");
    expect(row?.latestSeq).toBe(7);
  });

  it("deduplicates rows that arrive twice", async () => {
    const { server, client } = rig();
    server.sessions = [
      { id: SESSION_ID, hostId: HOST_ID, harnessId: HARNESS_ID, title: "A" },
      { id: SESSION_ID, hostId: HOST_ID, harnessId: HARNESS_ID, title: "A" },
    ];
    const rows = await client.listSessions();
    expect(rows).toHaveLength(1);
  });

  it("refreshes the access token once on 401 and retries the request", async () => {
    const { server, client } = rig();
    let meCalls = 0;
    server.routes.set("GET /api/v1/auth/me", () => {
      meCalls += 1;
      if (meCalls === 1) return { status: 401, body: { error: { code: "unauthenticated" } } };
      return { body: { user: { id: "user-1" } } };
    });
    await expect(client.me()).resolves.toMatchObject({ id: "user-1" });
    expect(server.requests.filter((request) => request.path === "/api/v1/auth/refresh")).toHaveLength(1);
  });

  it("surfaces 401 as AwAuthError when the token refresh fails", async () => {
    const { server, client } = rig();
    server.routes.set("GET /api/v1/auth/me", () => ({ status: 401, body: { error: { code: "unauthenticated" } } }));
    server.routes.set("POST /api/v1/auth/refresh", () => ({ status: 401, body: {} }));
    await expect(client.me()).rejects.toBeInstanceOf(AwAuthError);
  });
});

describe("auth refresh failure classification", () => {
  it("does not turn a transient refresh 5xx into an auth rejection", async () => {
    const server = new FakeServer();
    server.routes.set("GET /api/v1/auth/me", () => ({
      status: 401,
      body: { error: { code: "unauthenticated", message: "authentication required" } },
    }));
    server.routes.set("POST /api/v1/auth/refresh", () => ({
      status: 503,
      body: { error: { code: "internal", message: "refresh temporarily unavailable" } },
    }));
    const client = createAwClient({ fetchImpl: server.fetch });
    const error = await client.me().catch((caught: unknown) => caught);
    expect(error).toBeInstanceOf(AwRequestError);
    expect(error).not.toBeInstanceOf(AwAuthError);
    expect(error).toMatchObject({ code: AW_AUTH_UNVERIFIED_CODE, retryable: true, status: 401 });
  });

  it("does not turn a network failure on /auth/refresh into an auth rejection", async () => {
    const server = new FakeServer();
    server.routes.set("GET /api/v1/auth/me", () => ({
      status: 401,
      body: { error: { code: "unauthenticated", message: "authentication required" } },
    }));
    const fetchImpl: typeof fetch = (input, init) => {
      if (String(input).includes("/api/v1/auth/refresh")) {
        return Promise.reject(new TypeError("network is down"));
      }
      return server.fetch(input, init);
    };
    const client = createAwClient({ fetchImpl });
    const error = await client.me().catch((caught: unknown) => caught);
    expect(error).toBeInstanceOf(AwRequestError);
    expect(error).not.toBeInstanceOf(AwAuthError);
    expect(error).toMatchObject({ code: AW_AUTH_UNVERIFIED_CODE, retryable: true });
  });

  it("still reports a confirmed 401 refresh rejection as AwAuthError", async () => {
    const server = new FakeServer();
    server.routes.set("GET /api/v1/auth/me", () => ({
      status: 401,
      body: { error: { code: "unauthenticated", message: "authentication required" } },
    }));
    server.routes.set("POST /api/v1/auth/refresh", () => ({
      status: 401,
      body: { error: { code: "invalid_refresh_token", message: "refresh token is invalid or expired" } },
    }));
    const client = createAwClient({ fetchImpl: server.fetch });
    await expect(client.me()).rejects.toBeInstanceOf(AwAuthError);
  });

  it("reuses one transient refresh failure across ensureAuth and me", async () => {
    const server = new FakeServer();
    server.routes.set("GET /api/v1/auth/me", () => ({
      status: 401,
      body: { error: { code: "unauthenticated", message: "authentication required" } },
    }));
    server.routes.set("POST /api/v1/auth/refresh", () => ({
      status: 503,
      body: { error: { code: "internal", message: "refresh temporarily unavailable" } },
    }));
    const client = createAwClient({ fetchImpl: server.fetch });
    await client.ensureAuth?.();
    const error = await client.me().catch((caught: unknown) => caught);
    expect(error).toMatchObject({ code: AW_AUTH_UNVERIFIED_CODE, retryable: true });
    expect(server.requests.filter((request) => request.path === "/api/v1/auth/refresh")).toHaveLength(1);
  });

  it("reuses one confirmed refresh rejection across ensureAuth and me", async () => {
    const server = new FakeServer();
    server.routes.set("GET /api/v1/auth/me", () => ({
      status: 401,
      body: { error: { code: "unauthenticated", message: "authentication required" } },
    }));
    server.routes.set("POST /api/v1/auth/refresh", () => ({
      status: 401,
      body: { error: { code: "invalid_refresh_token", message: "refresh token is invalid or expired" } },
    }));
    const client = createAwClient({ fetchImpl: server.fetch });
    await client.ensureAuth?.();
    await expect(client.me()).rejects.toBeInstanceOf(AwAuthError);
    expect(server.requests.filter((request) => request.path === "/api/v1/auth/refresh")).toHaveLength(1);
  });

  it("times out a hung auth probe instead of pinning ensureAuth forever", async () => {
    vi.useFakeTimers();
    try {
      let aborted = false;
      const fetchImpl: typeof fetch = (_input, init) =>
        new Promise<Response>((_resolve, reject) => {
          const signal = init?.signal;
          if (signal === undefined || signal === null) return; // hangs forever without our timeout
          if (signal.aborted) {
            aborted = true;
            reject(new Error("aborted"));
            return;
          }
          signal.addEventListener("abort", () => {
            aborted = true;
            reject(new Error("aborted"));
          });
        });
      const client = createAwClient({ fetchImpl });
      const pending = client.ensureAuth?.();
      await vi.advanceTimersByTimeAsync(8_000);
      await expect(pending).resolves.toBeUndefined();
      expect(aborted).toBe(true);
    } finally {
      vi.useRealTimers();
    }
  });

  it("times out a hung refresh and reports the session as unverified", async () => {
    vi.useFakeTimers();
    try {
      let refreshAborted = false;
      const fetchImpl: typeof fetch = (input, init) => {
        const url = String(input);
        if (url.includes("/api/v1/auth/me")) {
          return Promise.resolve(new Response(JSON.stringify({ error: { code: "unauthenticated" } }), {
            status: 401,
            headers: { "content-type": "application/json" },
          }));
        }
        return new Promise<Response>((_resolve, reject) => {
          const signal = init?.signal;
          if (signal === undefined || signal === null) return;
          const onAbort = (): void => {
            refreshAborted = true;
            reject(new Error("aborted"));
          };
          if (signal.aborted) onAbort();
          else signal.addEventListener("abort", onAbort, { once: true });
        });
      };
      const client = createAwClient({ fetchImpl });
      const pending = client.me().catch((caught: unknown) => caught);
      await vi.advanceTimersByTimeAsync(8_000);
      const error = await pending;
      expect(refreshAborted).toBe(true);
      expect(error).toMatchObject({ code: AW_AUTH_UNVERIFIED_CODE, retryable: true });
    } finally {
      vi.useRealTimers();
    }
  });
});

describe("request governance", () => {
  it("renames and removes a host and invalidates the catalog cache", async () => {
    const { server, client } = rig();
    await client.hosts();
    const patch = server.requests.filter((request) => request.path === `/api/v1/hosts/${HOST_ID}` && request.method === "PATCH");
    expect(patch).toHaveLength(0);

    await client.renameHost?.(HOST_ID, "renamed");
    expect(server.requests.some((request) => request.path === `/api/v1/hosts/${HOST_ID}` && request.method === "PATCH")).toBe(true);

    const removed = await client.deleteHost?.(HOST_ID);
    expect(removed).toEqual({ uninstalled: true });
    expect(server.requests.some((request) => request.path === `/api/v1/hosts/${HOST_ID}` && request.method === "DELETE")).toBe(true);
    // The cache no longer serves the deleted host.
    const hosts = await client.hosts();
    expect(hosts.some((host) => host.id === HOST_ID)).toBe(false);
  });

  it("single-flights hosts() and listSessions() and serves repeats from the TTL cache", async () => {
    const { server, client } = rig();
    await Promise.all([client.hosts(), client.hosts(), client.listSessions(), client.listSessions()]);
    expect(server.requests.filter((request) => request.path === "/api/v1/hosts")).toHaveLength(1);
    expect(server.requests.filter((request) => request.path === "/api/v1/sessions")).toHaveLength(1);
    await client.hosts();
    await client.listSessions();
    expect(server.requests.filter((request) => request.path === "/api/v1/hosts")).toHaveLength(1);
    expect(server.requests.filter((request) => request.path === "/api/v1/sessions")).toHaveLength(1);
  });

  it("coalesces a burst of forced refreshes into one sessions read", async () => {
    const { server, client } = rig();
    await Promise.all([client.refreshSessions?.(), client.refreshSessions?.(), client.refreshSessions?.()]);
    expect(server.requests.filter((request) => request.path === "/api/v1/sessions")).toHaveLength(1);
  });

  it("refreshes the access token once for concurrent 401 responses", async () => {
    const { server, client } = rig();
    let sessionsFailed = false;
    let hostsFailed = false;
    server.routes.set("GET /api/v1/sessions", () => {
      if (!sessionsFailed) {
        sessionsFailed = true;
        return { status: 401, body: { error: { code: "unauthenticated" } } };
      }
      return { body: { sessions: [] } };
    });
    server.routes.set("GET /api/v1/hosts", () => {
      if (!hostsFailed) {
        hostsFailed = true;
        return { status: 401, body: { error: { code: "unauthenticated" } } };
      }
      return { body: { hosts: [] } };
    });
    await Promise.all([client.listSessions(), client.hosts()]);
    expect(server.requests.filter((request) => request.path === "/api/v1/auth/refresh")).toHaveLength(1);
  });
});

describe("catalog replacement", () => {
  it("deletes ids the server no longer returns instead of keeping a grow-only map", async () => {
    const { server, client } = rig();
    await client.listSessions();
    server.sessions = [];
    const rows = await client.refreshSessions?.();
    expect(rows).toEqual([]);
  });

  it("prunes an archived session immediately and never resurrects it from the cache", async () => {
    const { server, client } = rig();
    await client.listSessions();
    server.sessions = [];
    await client.archiveSession(SESSION_ID, true);
    const rows = await client.listSessions();
    expect(rows.some((row: AwSessionRow) => row.id === SESSION_ID)).toBe(false);
  });
});

describe("durable host queue", () => {
  it("advertises queue.v2 through server capabilities", () => {
    const { client } = rig();
    client.setServerCapabilities?.(["queue.v2"]);
    expect(client.supports("queue.v2")).toBe(true);
    expect(client.supports("attachments")).toBe(false);
  });

  it("adds, edits, removes, steers and retries queue items over REST", async () => {
    const { server, client } = rig();
    const item = await client.queueAdd?.(SESSION_ID, {
      clientItemId: "local-1",
      content: [{ type: "text", text: "next" }],
    });
    expect(item?.id).toBe("q-1");
    expect(server.queue.items).toHaveLength(1);
    await expect(client.queueEdit?.(SESSION_ID, "q-1", { revision: 1, content: [] })).resolves.toMatchObject({ revision: 2 });
    await expect(client.queueSteer?.(SESSION_ID, "q-1", 1)).resolves.toMatchObject({ commandId: "cmd-1", itemId: "q-1" });
    await expect(client.queueRetry?.(SESSION_ID, "q-1", 1)).resolves.toBeDefined();
    await client.queueRemove?.(SESSION_ID, "q-1", 1);
    const snapshot = await client.queueList?.(SESSION_ID);
    expect(snapshot?.items).toHaveLength(0);
  });

  it("surfaces queue revision conflicts as AwRequestError", async () => {
    const { server, client } = rig();
    server.routes.set("PATCH /api/v1/sessions/sess-1/queue/q-1", () => ({
      status: 409,
      body: { error: { code: "queue_revision_conflict", message: "stale revision", retryable: true } },
    }));
    const pending = client.queueEdit?.(SESSION_ID, "q-1", { revision: 99, content: [] });
    await expect(pending).rejects.toBeInstanceOf(AwRequestError);
  });
});

describe("assets", () => {
  it("uploads an image as multipart and returns the asset id", async () => {
    const { client } = rig();
    const file = new File([new Uint8Array([1, 2, 3])], "shot.png", { type: "image/png" });
    await expect(client.uploadAsset(file)).resolves.toEqual({
      assetId: "asset-1",
      url: "/api/v1/assets/asset-1?sig=x",
    });
  });
});

describe("session search", () => {
  it("searches with an encoded query, maps rows/snippets and exposes nextCursor", async () => {
    const { server, client } = rig();
    server.routes.set("GET /api/v1/sessions", () => ({
      body: {
        sessions: [
          {
            id: "sess-2",
            hostId: HOST_ID,
            harnessId: HARNESS_ID,
            harnessKind: "dsh",
            title: "Fix flaky",
            cwd: "/work/repo",
            updatedAt: "2026-11-12T10:00:00Z",
            snippet: "matched excerpt",
          },
        ],
        nextCursor: "cursor-2",
      },
    }));
    const page = await client.searchSessions!("Fix flaky/2", { limit: 5, cursor: "cur/1" });
    expect(page.rows[0]).toMatchObject({
      id: "sess-2",
      title: "Fix flaky",
      cwd: "/work/repo",
      hostName: "WK-HOME",
      snippet: "matched excerpt",
      capabilities: { create: true, send: true, approve: true },
    });
    expect(page.hasMore).toBe(true);
    expect(page.nextCursor).toBe("cursor-2");
    const request = server.requests.find((entry) => entry.path === "/api/v1/sessions");
    expect(request?.search).toBe("?query=Fix+flaky%2F2&limit=5&cursor=cur%2F1");
  });

  it("skips the network for empty queries and pre-aborted signals", async () => {
    const { server, client } = rig();
    await expect(client.searchSessions!("   ")).resolves.toEqual({ rows: [], hasMore: false });
    expect(server.requests.filter((entry) => entry.path === "/api/v1/sessions")).toHaveLength(0);

    const controller = new AbortController();
    controller.abort();
    await expect(client.searchSessions!("fix", { signal: controller.signal })).rejects.toMatchObject({
      code: "aborted",
      status: 0,
    });
    expect(server.requests.filter((entry) => entry.path === "/api/v1/sessions")).toHaveLength(0);
  });

  it("maps an in-flight abort to an aborted AwRequestError", async () => {
    const { server, client } = rig();
    server.routes.set(
      "GET /api/v1/sessions",
      (init) =>
        new Promise((_resolve, reject) => {
          init.signal?.addEventListener(
            "abort",
            () => reject(Object.assign(new Error("aborted"), { name: "AbortError" })),
            { once: true },
          );
        }),
    );
    const controller = new AbortController();
    const pending = client.searchSessions!("fix", { signal: controller.signal });
    controller.abort();
    await expect(pending).rejects.toMatchObject({ code: "aborted", status: 0 });
  });

  it("surfaces search HTTP failures as typed AwRequestError", async () => {
    const { server, client } = rig();
    server.routes.set("GET /api/v1/sessions", () => ({
      status: 500,
      body: { error: { code: "search_failed", message: "search unavailable", retryable: true } },
    }));
    await expect(client.searchSessions!("fix")).rejects.toMatchObject({
      code: "search_failed",
      status: 500,
      message: "search unavailable",
    });
  });

  it("reports hasMore for a full page and listSessions tolerates nextCursor without auto-paging", async () => {
    const { server, client } = rig();
    server.routes.set("GET /api/v1/sessions", () => ({
      body: { sessions: server.sessions, nextCursor: "next-page" },
    }));
    const page = await client.searchSessions!("fix", { limit: 1 });
    expect(page.hasMore).toBe(true);
    expect(page.nextCursor).toBe("next-page");
    // listSessions keeps returning the first page and never follows nextCursor.
    const before = server.requests.filter((entry) => entry.path === "/api/v1/sessions").length;
    const rows = await client.listSessions();
    expect(rows).toHaveLength(1);
    expect(server.requests.filter((entry) => entry.path === "/api/v1/sessions")).toHaveLength(before + 1);

    server.routes.set("GET /api/v1/sessions", () => ({ body: { sessions: server.sessions } }));
    const fullPage = await (async () => {
      const { client: fresh } = rig();
      return fresh.searchSessions!("fix", { limit: 1 });
    })();
    expect(fullPage.rows).toHaveLength(1);
    expect(fullPage.hasMore).toBe(true);
  });
});
