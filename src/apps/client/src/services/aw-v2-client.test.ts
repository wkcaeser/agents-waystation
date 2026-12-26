// Behavioural tests for the shared WTP v2 client's fatal auth/protocol handling.
//
// The transport is client-core's FakeTransport, so the real AwV2Client state,
// recovery, reconnect and terminal-error paths run without a WebSocket.

import { afterEach, describe, expect, it, vi } from "vitest";
import * as fx from "../../../../packages/client-core/src/v2/testFixtures";
import { AwAuthError, AwRequestError, type AwClient, type AwHost, type AwSessionRow } from "./aw-client";
import {
  createAwV2Client,
  parseSessionAccessResult,
  SharedV2Transport,
  V2_AUTH_RECOVERY_VERIFY_TIMEOUT_MS,
  type AwV2Client,
  type AwV2TerminalError,
} from "./aw-v2-client";

class FakeAuthClient implements AwClient {
  meCalls = 0;
  ensureAuthCalls = 0;
  meError: unknown = null;
  ensureAuthError: unknown = null;
  meDeferred: Promise<{ id: string }> | null = null;
  capabilities: readonly string[] = [];

  async me(): Promise<{ id: string }> {
    this.meCalls += 1;
    if (this.meDeferred !== null) return this.meDeferred;
    if (this.meError !== null) throw this.meError;
    return { id: "user-1" };
  }

  async ensureAuth(): Promise<void> {
    this.ensureAuthCalls += 1;
    if (this.ensureAuthError !== null) throw this.ensureAuthError;
  }

  setServerCapabilities(capabilities: readonly string[]): void {
    this.capabilities = capabilities;
  }

  supports(): boolean {
    return false;
  }

  async hosts(): Promise<AwHost[]> {
    return [];
  }

  async listSessions(): Promise<AwSessionRow[]> {
    return [];
  }

  async markRead(): Promise<void> {
    return Promise.resolve();
  }

  selectHost(): void {}

  async uploadAsset(): Promise<{ assetId: string; url: string }> {
    throw new Error("not used");
  }

  async archiveSession(): Promise<void> {
    return Promise.resolve();
  }
}

/** Transport whose connect waits for manual release and whose disconnect
 * rejects the pending waiter, mirroring WaystationV2Socket. */
class PendingConnectTransport extends fx.FakeTransport {
  connectCalls = 0;
  private pending: Array<{ resolve: () => void; reject: (error: Error) => void }> = [];

  async connect(): Promise<void> {
    this.connectCalls += 1;
    await new Promise<void>((resolve, reject) => {
      this.pending.push({ resolve, reject });
    });
    this.open = true;
    this.emitState("online");
  }

  disconnect(): void {
    this.open = false;
    this.emitState("offline");
    for (const entry of this.pending.splice(0)) entry.reject(new Error("realtime socket disconnected"));
  }

  acceptNext(): void {
    const entry = this.pending.shift();
    entry?.resolve();
  }
}

/** Minimal browser WebSocket fake for exercising SharedV2Transport's real
 * createSocket/socket-assignment path. */
class BootstrapFakeWebSocket {
  static instances: BootstrapFakeWebSocket[] = [];
  readyState = 0;
  binaryType = "blob";
  onopen: (() => void) | null = null;
  onmessage: ((event: { data: ArrayBuffer }) => void) | null = null;
  onclose: ((event: { wasClean: boolean; code: number; reason: string }) => void) | null = null;
  onerror: (() => void) | null = null;

  constructor(
    readonly url: string,
    readonly protocol?: string,
  ) {
    BootstrapFakeWebSocket.instances.push(this);
  }

  send(_data: Uint8Array): void {}
  close(): void {
    this.readyState = 3;
  }
  accept(): void {
    this.readyState = 1;
    this.onopen?.();
  }
}

interface Rig {
  client: FakeAuthClient;
  transport: fx.FakeTransport;
  v2: AwV2Client;
  terminal: AwV2TerminalError[];
  redirects: number;
}

const rigs: Rig[] = [];

function setup(): Rig {
  const client = new FakeAuthClient();
  const transport = new fx.FakeTransport();
  const terminal: AwV2TerminalError[] = [];
  const rig: Rig = {
    client,
    transport,
    terminal,
    redirects: 0,
    v2: createAwV2Client(client, {
      transport,
      deviceId: "test-device",
      redirectToLogin: () => {
        rig.redirects += 1;
      },
      onTerminalError: (error) => terminal.push(error),
      controller: { timeouts: { commandMs: 1_000, openMs: 500, fetchMs: 500 } },
    }),
  };
  rigs.push(rig);
  return rig;
}

afterEach(() => {
  for (const rig of rigs.splice(0, rigs.length)) rig.v2.dispose();
});

async function waitFor(check: () => boolean, timeoutMs = 1_000): Promise<void> {
  const start = Date.now();
  while (!check()) {
    if (Date.now() - start > timeoutMs) throw new Error("waitFor timeout");
    await new Promise((resolve) => setTimeout(resolve, 2));
  }
}

describe("AwV2Client fatal auth handling", () => {
  it("runs one auth refresh for concurrent unauthorized frames and reconnects", async () => {
    const rig = setup();
    await rig.v2.connect();
    expect(rig.v2.connectionState()).toBe("online");

    rig.transport.deliver(fx.errorFrame("unauthorized", "authentication failed"));
    rig.transport.deliver(fx.errorFrame("unauthorized", "authentication failed"));
    await waitFor(() => rig.client.meCalls === 1 && rig.v2.connectionState() === "online");
    expect(rig.client.ensureAuthCalls).toBe(1);
    expect(rig.client.meCalls).toBe(1);
    expect(rig.v2.terminalError()).toBeNull();
    expect(rig.terminal).toEqual([]);
    expect(rig.redirects).toBe(0);

    // A negotiated hello completes the cycle: a later rejection may refresh
    // once more instead of being treated as a loop.
    rig.transport.deliver(fx.helloFrame("v2"));
    rig.transport.deliver(fx.errorFrame("unauthorized", "authentication failed"));
    await waitFor(() => rig.client.meCalls === 2 && rig.v2.connectionState() === "online");
    expect(rig.client.ensureAuthCalls).toBe(2);
    expect(rig.terminal).toEqual([]);
    expect(rig.redirects).toBe(0);
  });

  it("stops reconnecting and redirects when the auth refresh fails", async () => {
    const rig = setup();
    await rig.v2.connect();
    rig.client.meError = new AwAuthError("Your session has expired.", "unauthenticated");

    rig.transport.deliver(fx.errorFrame("unauthorized", "authentication failed"));
    await waitFor(() => rig.redirects === 1);
    expect(rig.v2.terminalError()).toMatchObject({
      kind: "unauthorized",
      code: "unauthenticated",
      message: "Your session has expired.",
    });
    expect(rig.v2.connectionState()).toBe("error");
    expect(rig.terminal).toEqual([rig.v2.terminalError()]);
    expect(rig.client.ensureAuthCalls).toBe(1);
    expect(rig.client.meCalls).toBe(1);

    // Duplicate failures/frames do not re-run refresh, re-notify or redirect.
    rig.transport.deliver(fx.errorFrame("unauthorized", "authentication failed"));
    rig.transport.emitState("error", "unauthorized");
    await new Promise((resolve) => setTimeout(resolve, 20));
    expect(rig.client.ensureAuthCalls).toBe(1);
    expect(rig.client.meCalls).toBe(1);
    expect(rig.terminal).toHaveLength(1);
    expect(rig.redirects).toBe(1);

    // An explicit retry clears the terminal state; a successful online state
    // after reconnect leaves no stale error.
    rig.client.meError = null;
    await rig.v2.connect();
    expect(rig.v2.terminalError()).toBeNull();
    expect(rig.v2.connectionState()).toBe("online");
  });

  it("keeps the session and reconnects when auth verification fails with a network error", async () => {
    const rig = setup();
    await rig.v2.connect();
    rig.client.meError = new AwRequestError("network down", "network_error", 0, true);

    rig.transport.deliver(fx.errorFrame("unauthorized", "authentication failed"));
    await waitFor(() => rig.client.meCalls === 1 && rig.v2.connectionState() === "online");
    expect(rig.v2.terminalError()).toBeNull();
    expect(rig.terminal).toEqual([]);
    expect(rig.redirects).toBe(0);
    expect(rig.transport.open).toBe(true);

    // A later real auth rejection still runs recovery and can terminate.
    rig.client.meError = new AwAuthError("Your session has expired.", "unauthenticated");
    rig.transport.deliver(fx.errorFrame("unauthorized", "authentication failed"));
    await waitFor(() => rig.redirects === 1);
    expect(rig.v2.terminalError()?.kind).toBe("unauthorized");
    expect(rig.client.meCalls).toBe(2);
  });

  it("keeps the session and reconnects when auth verification fails with HTTP 5xx", async () => {
    const rig = setup();
    await rig.v2.connect();
    rig.client.meError = new AwRequestError("server error", "http_500", 500, true);

    rig.transport.deliver(fx.errorFrame("unauthorized", "authentication failed"));
    await waitFor(() => rig.client.meCalls === 1 && rig.v2.connectionState() === "online");
    expect(rig.v2.terminalError()).toBeNull();
    expect(rig.terminal).toEqual([]);
    expect(rig.redirects).toBe(0);
    expect(rig.transport.open).toBe(true);
  });

  it("treats a second rejection after a successful refresh without hello as terminal", async () => {
    const rig = setup();
    await rig.v2.connect();
    rig.transport.deliver(fx.errorFrame("unauthorized", "authentication failed"));
    await waitFor(() => rig.client.meCalls === 1 && rig.v2.connectionState() === "online");

    // No hello negotiated between the two rejections: do not loop refresh.
    rig.transport.deliver(fx.errorFrame("unauthorized", "authentication failed"));
    await waitFor(() => rig.redirects === 1);
    expect(rig.client.meCalls).toBe(1);
    expect(rig.terminal).toHaveLength(1);
    expect(rig.v2.terminalError()?.kind).toBe("unauthorized");
  });

  it("treats an unauthorized close state (no error frame) through the same path", async () => {
    const rig = setup();
    await rig.v2.connect();
    rig.transport.open = false;
    rig.transport.emitState("error", "unauthorized");
    await waitFor(() => rig.client.meCalls === 1 && rig.v2.connectionState() === "online");
    expect(rig.client.ensureAuthCalls).toBe(1);
    expect(rig.terminal).toEqual([]);
    expect(rig.redirects).toBe(0);
  });

  it("treats protocol mismatch as terminal without auth refresh or redirect", async () => {
    const rig = setup();
    await rig.v2.connect();
    rig.transport.deliver(fx.errorFrame("protocol_mismatch", "this server speaks waystation v3"));
    await waitFor(() => rig.terminal.length === 1);
    expect(rig.terminal[0]).toEqual({
      kind: "protocol_mismatch",
      code: "protocol_mismatch",
      message: "this server speaks waystation v3",
    });
    expect(rig.v2.terminalError()).toEqual(rig.terminal[0]);
    expect(rig.v2.connectionState()).toBe("error");
    expect(rig.client.ensureAuthCalls).toBe(0);
    expect(rig.client.meCalls).toBe(0);
    expect(rig.redirects).toBe(0);

    // Duplicate terminal reports (error frame + socket state) are idempotent.
    rig.transport.deliver(fx.errorFrame("protocol_mismatch", "this server speaks waystation v3"));
    rig.transport.emitState("error", "protocol_mismatch");
    await new Promise((resolve) => setTimeout(resolve, 10));
    expect(rig.terminal).toHaveLength(1);
  });

  it("treats a protocol-mismatch transport state as terminal without an error frame", async () => {
    const rig = setup();
    await rig.v2.connect();
    rig.transport.emitState("error", "protocol_mismatch");
    await waitFor(() => rig.terminal.length === 1);
    expect(rig.v2.terminalError()).toMatchObject({ kind: "protocol_mismatch", code: "protocol_mismatch" });
    expect(rig.v2.connectionState()).toBe("error");
    expect(rig.client.ensureAuthCalls).toBe(0);
    expect(rig.client.meCalls).toBe(0);
    expect(rig.redirects).toBe(0);
  });

  it("ignores retryable rate-limit and other non-fatal error frames", async () => {
    const rig = setup();
    await rig.v2.connect();
    rig.transport.deliver(fx.errorFrame("rate_limited", "too many commands; retry later", true));
    rig.transport.deliver(fx.errorFrame("internal", "temporary", true));
    await new Promise((resolve) => setTimeout(resolve, 10));
    expect(rig.v2.terminalError()).toBeNull();
    expect(rig.v2.connectionState()).toBe("online");
    expect(rig.terminal).toEqual([]);
    expect(rig.redirects).toBe(0);
    expect(rig.client.ensureAuthCalls).toBe(0);
    expect(rig.client.meCalls).toBe(0);
  });

  it("treats a transiently unverified session probe as retryable, not terminal", async () => {
    const rig = setup();
    await rig.v2.connect();
    rig.client.meError = new AwRequestError(
      "Could not verify your session. Please try again.",
      "auth_unverified",
      401,
      true,
    );
    rig.transport.deliver(fx.errorFrame("unauthorized", "authentication failed"));
    await waitFor(() => rig.client.meCalls === 1 && rig.v2.connectionState() === "online");
    expect(rig.v2.terminalError()).toBeNull();
    expect(rig.terminal).toEqual([]);
    expect(rig.redirects).toBe(0);
  });

  it("backs off across repeated transient failures instead of resetting on raw online", async () => {
    vi.useFakeTimers();
    try {
      const rig = setup();
      await rig.v2.connect();
      rig.client.meError = new AwRequestError("offline", "network_error", 0, true);
      const connectSpy = vi.spyOn(rig.transport, "connect");

      rig.transport.deliver(fx.errorFrame("unauthorized", "authentication failed"));
      await vi.advanceTimersByTimeAsync(0);
      expect(rig.client.meCalls).toBe(1);
      expect(connectSpy).toHaveBeenCalledTimes(1);
      expect(rig.v2.connectionState()).toBe("online");

      rig.transport.open = false;
      rig.transport.deliver(fx.errorFrame("unauthorized", "authentication failed"));
      await vi.advanceTimersByTimeAsync(0);
      expect(rig.client.meCalls).toBe(2);
      // The stale socket is dropped immediately so the footer reports offline
      // while the backoff waits, and raw online must not reset the attempt count.
      expect(rig.v2.connectionState()).toBe("offline");
      expect(connectSpy).toHaveBeenCalledTimes(1);

      rig.v2.wake(true);
      await vi.advanceTimersByTimeAsync(500);
      expect(connectSpy).toHaveBeenCalledTimes(1);
      await vi.advanceTimersByTimeAsync(500);
      expect(connectSpy).toHaveBeenCalledTimes(2);
      expect(rig.v2.connectionState()).toBe("online");
    } finally {
      vi.useRealTimers();
    }
  });

  it("waits for an in-flight auth recovery before a concurrent connect", async () => {
    const rig = setup();
    await rig.v2.connect();
    rig.transport.open = false;
    let resolveMe!: (value: { id: string }) => void;
    rig.client.meDeferred = new Promise((resolve) => {
      resolveMe = resolve;
    });
    const connectSpy = vi.spyOn(rig.transport, "connect");
    rig.transport.deliver(fx.errorFrame("unauthorized", "authentication failed"));
    await waitFor(() => rig.client.meCalls === 1);

    const retry = rig.v2.connect();
    await new Promise((resolve) => setTimeout(resolve, 20));
    expect(connectSpy).not.toHaveBeenCalled();

    resolveMe({ id: "user-1" });
    await retry;
    expect(connectSpy).toHaveBeenCalledTimes(1);
    expect(rig.v2.connectionState()).toBe("online");
    expect(rig.terminal).toEqual([]);
    expect(rig.redirects).toBe(0);
  });

  it("does not let concurrent connect() calls bypass a transient backoff", async () => {
    vi.useFakeTimers();
    try {
      const rig = setup();
      await rig.v2.connect();
      rig.transport.open = false;
      let rejectMe!: (error: unknown) => void;
      rig.client.meDeferred = new Promise<{ id: string }>((_resolve, reject) => {
        rejectMe = reject;
      });
      const connectSpy = vi.spyOn(rig.transport, "connect");
      rig.transport.deliver(fx.errorFrame("unauthorized", "authentication failed"));
      for (let i = 0; i < 10; i += 1) await Promise.resolve();
      expect(rig.client.meCalls).toBe(1);

      const first = rig.v2.connect();
      const second = rig.v2.connect();
      for (let i = 0; i < 5; i += 1) await Promise.resolve();
      expect(connectSpy).not.toHaveBeenCalled();

      rejectMe(new AwRequestError("offline", "network_error", 0, true));
      for (let i = 0; i < 20; i += 1) await Promise.resolve();
      await expect(first).rejects.toMatchObject({ code: "reconnect_pending" });
      await expect(second).rejects.toMatchObject({ code: "reconnect_pending" });
      expect(connectSpy).not.toHaveBeenCalled();

      // The recovery's scheduled backoff timer still owns the reconnect.
      await vi.advanceTimersByTimeAsync(0);
      expect(connectSpy).toHaveBeenCalledTimes(1);
      expect(rig.v2.connectionState()).toBe("online");
    } finally {
      vi.useRealTimers();
    }
  });

  it("lets an explicit retryNow connect preempt transient backoff", async () => {
    vi.useFakeTimers();
    try {
      const rig = setup();
      await rig.v2.connect();
      rig.transport.open = false;
      let rejectMe!: (error: unknown) => void;
      rig.client.meDeferred = new Promise<{ id: string }>((_resolve, reject) => {
        rejectMe = reject;
      });
      const connectSpy = vi.spyOn(rig.transport, "connect");
      rig.transport.deliver(fx.errorFrame("unauthorized", "authentication failed"));
      for (let i = 0; i < 10; i += 1) await Promise.resolve();

      const retry = rig.v2.connect({ retryNow: true });
      rejectMe(new AwRequestError("offline", "network_error", 0, true));
      for (let i = 0; i < 20; i += 1) await Promise.resolve();
      await expect(retry).resolves.toBeUndefined();
      expect(connectSpy).toHaveBeenCalledTimes(1);
      expect(rig.v2.connectionState()).toBe("online");
      // The backoff timer was replaced by the explicit attempt.
      await vi.advanceTimersByTimeAsync(5_000);
      expect(connectSpy).toHaveBeenCalledTimes(1);
    } finally {
      vi.useRealTimers();
    }
  });

  it("reschedules backoff when the recovery reconnect rejects", async () => {
    vi.useFakeTimers();
    try {
      const rig = setup();
      await rig.v2.connect();
      rig.transport.open = false;
      rig.client.meError = new AwRequestError("offline", "network_error", 0, true);
      rig.transport.connectError = new Error("still offline");
      const connectSpy = vi.spyOn(rig.transport, "connect");
      rig.transport.deliver(fx.errorFrame("unauthorized", "authentication failed"));
      await vi.advanceTimersByTimeAsync(0);
      expect(rig.client.meCalls).toBe(1);
      expect(connectSpy).toHaveBeenCalledTimes(1);

      await vi.advanceTimersByTimeAsync(999);
      expect(connectSpy).toHaveBeenCalledTimes(1);
      rig.transport.connectError = null;
      await vi.advanceTimersByTimeAsync(1);
      expect(connectSpy).toHaveBeenCalledTimes(2);
      expect(rig.v2.connectionState()).toBe("online");
    } finally {
      vi.useRealTimers();
    }
  });

  it("retries an initial connect failure with capped backoff", async () => {
    vi.useFakeTimers();
    try {
      const rig = setup();
      rig.transport.connectError = new Error("offline at boot");
      await expect(rig.v2.connect()).rejects.toThrow("offline at boot");
      const connectSpy = vi.spyOn(rig.transport, "connect");

      await vi.advanceTimersByTimeAsync(999);
      expect(connectSpy).not.toHaveBeenCalled();
      await vi.advanceTimersByTimeAsync(1);
      expect(connectSpy).toHaveBeenCalledTimes(1);

      // Still offline: the next attempt backs off to 2s, not another 1s.
      await vi.advanceTimersByTimeAsync(1_999);
      expect(connectSpy).toHaveBeenCalledTimes(1);
      rig.transport.connectError = null;
      await vi.advanceTimersByTimeAsync(1);
      expect(connectSpy).toHaveBeenCalledTimes(2);
      expect(rig.v2.connectionState()).toBe("online");
    } finally {
      vi.useRealTimers();
    }
  });

  it("reschedules a failed reconnect after a successful auth recovery", async () => {
    vi.useFakeTimers();
    try {
      const rig = setup();
      await rig.v2.connect();
      rig.transport.open = false;
      rig.transport.connectError = new Error("connect failed after refresh");
      const connectSpy = vi.spyOn(rig.transport, "connect");
      rig.transport.deliver(fx.errorFrame("unauthorized", "authentication failed"));
      await vi.advanceTimersByTimeAsync(0);
      expect(rig.client.meCalls).toBe(1);
      expect(rig.v2.terminalError()).toBeNull();
      expect(rig.redirects).toBe(0);
      const afterRecoveryAttempt = connectSpy.mock.calls.length;
      expect(afterRecoveryAttempt).toBeGreaterThanOrEqual(1);

      // The reconnect after verified auth failed; the next attempt is armed
      // for 1s instead of being swallowed/retried immediately.
      await vi.advanceTimersByTimeAsync(999);
      expect(connectSpy.mock.calls.length).toBe(afterRecoveryAttempt);
      rig.transport.connectError = null;
      await vi.advanceTimersByTimeAsync(1);
      expect(connectSpy.mock.calls.length).toBe(afterRecoveryAttempt + 1);
      expect(rig.v2.connectionState()).toBe("online");
    } finally {
      vi.useRealTimers();
    }
  });

  it("lets a user-initiated createSession preempt transient auth backoff", async () => {
    vi.useFakeTimers();
    try {
      const rig = setup();
      await rig.v2.connect();
      rig.transport.open = false;
      let rejectMe!: (error: unknown) => void;
      rig.client.meDeferred = new Promise<{ id: string }>((_resolve, reject) => {
        rejectMe = reject;
      });
      const connectSpy = vi.spyOn(rig.transport, "connect");
      rig.transport.deliver(fx.errorFrame("unauthorized", "authentication failed"));
      for (let i = 0; i < 10; i += 1) await Promise.resolve();
      expect(rig.client.meCalls).toBe(1);

      const created = rig.v2
        .createSession({ initialText: "hi", knownSessionIds: [] })
        .catch((error: unknown) => error);
      rejectMe(new AwRequestError("offline", "network_error", 0, true));
      for (let i = 0; i < 30; i += 1) await Promise.resolve();
      const error = await created;
      // createSession connected immediately instead of failing with
      // reconnect_pending; FakeAuthClient simply has no host to create on.
      expect(error).toMatchObject({ code: "unsupported_capability" });
      expect(connectSpy).toHaveBeenCalledTimes(1);
      expect(rig.v2.connectionState()).toBe("online");
      await vi.advanceTimersByTimeAsync(5_000);
      expect(connectSpy).toHaveBeenCalledTimes(1);
    } finally {
      vi.useRealTimers();
    }
  });

  it("bounds auth recovery verification so a hung me() cannot block concurrent connect", async () => {
    vi.useFakeTimers();
    try {
      const rig = setup();
      await rig.v2.connect();
      rig.transport.open = false;
      rig.client.meDeferred = new Promise<{ id: string }>(() => {});
      const connectSpy = vi.spyOn(rig.transport, "connect");
      rig.transport.deliver(fx.errorFrame("unauthorized", "authentication failed"));
      for (let i = 0; i < 10; i += 1) await Promise.resolve();
      expect(rig.client.meCalls).toBe(1);

      const retry = rig.v2.connect();
      const retryResult = expect(retry).rejects.toMatchObject({ code: "reconnect_pending" });
      for (let i = 0; i < 5; i += 1) await Promise.resolve();
      expect(connectSpy).not.toHaveBeenCalled();

      await vi.advanceTimersByTimeAsync(V2_AUTH_RECOVERY_VERIFY_TIMEOUT_MS);
      await retryResult;
      expect(rig.v2.terminalError()).toBeNull();
      expect(rig.redirects).toBe(0);
      await vi.advanceTimersByTimeAsync(1);
      expect(connectSpy).toHaveBeenCalledTimes(1);
      expect(rig.v2.connectionState()).toBe("online");
    } finally {
      vi.useRealTimers();
    }
  });
});

describe("SharedV2Transport connection lifecycle", () => {
  it("opens a fresh connection after disconnect instead of reusing a pending promise", async () => {
    const inner = new PendingConnectTransport();
    const shared = SharedV2Transport.overTransport(inner);
    const first = shared.connect();
    expect(inner.connectCalls).toBe(1);
    shared.disconnect();
    await expect(first).rejects.toThrow();

    const second = shared.connect();
    expect(inner.connectCalls).toBe(2);
    inner.acceptNext();
    await expect(second).resolves.toBeUndefined();
    expect(shared.isOpen()).toBe(true);
  });

  it("bounds a hung beforeConnect preparation so it cannot pin the connection", async () => {
    const shared = new SharedV2Transport({
      deviceIdProvider: async () => "device-1",
      beforeConnect: () => new Promise<void>(() => {}),
      connectPrepareTimeoutMs: 25,
    });
    await expect(shared.connect()).rejects.toThrow(/timed out/);
    // A later attempt starts fresh rather than joining the abandoned promise.
    await expect(shared.connect()).rejects.toThrow(/timed out/);
  });

  it("uses one prepare deadline across beforeConnect and device identity", async () => {
    const shared = new SharedV2Transport({
      beforeConnect: () => new Promise<void>((resolve) => setTimeout(resolve, 20)),
      deviceIdProvider: () => new Promise<string>((resolve) => setTimeout(() => resolve("device"), 20)),
      connectPrepareTimeoutMs: 30,
    });
    await expect(shared.connect()).rejects.toThrow(/timed out/);
  });

  it("does not install a stale socket when preparation loses a generation race", async () => {
    BootstrapFakeWebSocket.instances = [];
    let resolveDevice!: (id: string) => void;
    let deviceCalls = 0;
    const shared = new SharedV2Transport({
      pingIntervalMs: 0,
      connectPrepareTimeoutMs: 500,
      WebSocketImpl: BootstrapFakeWebSocket as unknown as typeof WebSocket,
      deviceIdProvider: () => {
        deviceCalls += 1;
        if (deviceCalls === 1) {
          return new Promise<string>((resolve) => {
            resolveDevice = resolve;
          });
        }
        return Promise.resolve("device-2");
      },
    });
    const first = shared.connect();
    for (let i = 0; i < 5; i += 1) await Promise.resolve();
    expect(deviceCalls).toBe(1);

    resolveDevice("device-1");
    queueMicrotask(() => shared.disconnect());
    await expect(first).rejects.toThrow(/superseded/);
    expect(deviceCalls).toBe(1);

    shared.wake(true);
    for (let i = 0; i < 20 && BootstrapFakeWebSocket.instances.length === 0; i += 1) {
      await Promise.resolve();
    }
    expect(deviceCalls).toBe(2);
    expect(BootstrapFakeWebSocket.instances).toHaveLength(1);
    const socket = BootstrapFakeWebSocket.instances[0]!;
    socket.accept();
    for (let i = 0; i < 10; i += 1) await Promise.resolve();
    expect(shared.isOpen()).toBe(true);
    shared.disconnect();
  });
});

describe("AwV2Client session access", () => {
  it("connects on demand and sends an empty token for a status read without opening the session", async () => {
    const rig = setup();
    expect(rig.transport.open).toBe(false);
    const promise = rig.v2.sessionAccess("sess-codex");
    await waitFor(() => rig.transport.commands.length === 1);
    expect(rig.transport.open).toBe(true);
    expect(rig.transport.subscribers).toHaveLength(0);

    const command = rig.transport.commands[0]!;
    expect(command.sessionId).toBe("sess-codex");
    expect(command.command.case).toBe("sessionAccess");
    if (command.command.case !== "sessionAccess") throw new Error("unexpected command");
    expect(command.command.value.takeoverToken).toBe("");

    rig.transport.deliver(fx.commandResultFrame(command.commandId, "accepted"));
    rig.transport.deliver(
      fx.commandResultFrame(command.commandId, "succeeded", {
        resultJson: JSON.stringify({ status: "occupied", owner: "local", takeoverToken: "tok-1" }),
      }),
    );
    await expect(promise).resolves.toEqual({
      status: "occupied",
      owner: "local",
      takeoverToken: "tok-1",
      released: false,
    });
  });

  it("sends a confirmed takeover token verbatim and resolves only the terminal result", async () => {
    const rig = setup();
    const promise = rig.v2.sessionAccess("sess-codex", { takeoverToken: "tok-old" });
    await waitFor(() => rig.transport.commands.length === 1);
    const command = rig.transport.commands[0]!;
    expect(command.command.case).toBe("sessionAccess");
    if (command.command.case !== "sessionAccess") throw new Error("unexpected command");
    expect(command.command.value.takeoverToken).toBe("tok-old");

    rig.transport.deliver(fx.commandResultFrame(command.commandId, "accepted"));
    rig.transport.deliver(fx.commandResultFrame(command.commandId, "running"));
    await Promise.resolve();
    // An admitted command is not a released lock yet.
    let settled = false;
    void promise.then(() => {
      settled = true;
    });
    await new Promise((resolve) => setTimeout(resolve, 10));
    expect(settled).toBe(false);

    rig.transport.deliver(
      fx.commandResultFrame(command.commandId, "succeeded", {
        resultJson: JSON.stringify({ status: "available" }),
      }),
    );
    await expect(promise).resolves.toEqual({ status: "available", takeoverToken: "", released: false });
  });

  it("rejects with the Server error code when a stale takeover token is refused", async () => {
    const rig = setup();
    const promise = rig.v2.sessionAccess("sess-codex", { takeoverToken: "tok-old" });
    await waitFor(() => rig.transport.commands.length === 1);
    const command = rig.transport.commands[0]!;
    rig.transport.deliver(fx.commandResultFrame(command.commandId, "accepted"));
    rig.transport.deliver(
      fx.commandResultFrame(command.commandId, "failed", {
        errorCode: "session_access_stale",
        errorMessage: "the owner changed",
      }),
    );
    await expect(promise).rejects.toMatchObject({
      code: "session_access_stale",
      commandId: command.commandId,
      state: "failed",
    });
  });

  it("never reports malformed or unknown result JSON as available", () => {
    expect(parseSessionAccessResult("")).toEqual({ status: "unknown", takeoverToken: "", released: false });
    expect(parseSessionAccessResult("not json")).toEqual({
      status: "unknown",
      takeoverToken: "",
      released: false,
    });
    expect(parseSessionAccessResult(JSON.stringify({ status: "gone", takeoverToken: 7 }))).toEqual({
      status: "unknown",
      takeoverToken: "",
      released: false,
    });
    expect(parseSessionAccessResult(JSON.stringify({ status: "unsupported", takeoverToken: "tok" }))).toEqual({
      status: "unsupported",
      takeoverToken: "tok",
      released: false,
    });
  });

  it("parses verified owner and released fields while dropping invalid owner values", () => {
    expect(
      parseSessionAccessResult(
        JSON.stringify({ status: "occupied", owner: "local", takeoverToken: "tok", released: "yes" }),
      ),
    ).toEqual({ status: "occupied", owner: "local", takeoverToken: "tok", released: false });
    expect(
      parseSessionAccessResult(JSON.stringify({ status: "unknown", owner: "external", released: true })),
    ).toEqual({ status: "unknown", owner: "external", takeoverToken: "", released: true });
    expect(
      parseSessionAccessResult(JSON.stringify({ status: "unknown", owner: "shared", released: true })),
    ).toEqual({ status: "unknown", takeoverToken: "", released: true });
  });
});
