// Behavioural tests for the shared WTP v2 client's fatal auth/protocol handling.
//
// The transport is client-core's FakeTransport, so the real AwV2Client state,
// recovery, reconnect and terminal-error paths run without a WebSocket.

import { afterEach, describe, expect, it } from "vitest";
import * as fx from "../../../../packages/client-core/src/v2/testFixtures";
import { AwAuthError, AwRequestError, type AwClient, type AwHost, type AwSessionRow } from "./aw-client";
import { createAwV2Client, type AwV2Client, type AwV2TerminalError } from "./aw-v2-client";

class FakeAuthClient implements AwClient {
  meCalls = 0;
  ensureAuthCalls = 0;
  meError: unknown = null;
  ensureAuthError: unknown = null;
  capabilities: readonly string[] = [];

  async me(): Promise<{ id: string }> {
    this.meCalls += 1;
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
});
