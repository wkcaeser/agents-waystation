// Behavioural tests for the v2 browser socket: auth-first ordering, queued
// writes, reconnect re-subscription and frame dispatch. The fake WebSocket
// decodes the real protobuf frames so assertions cover the wire format.

import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import { create, fromBinary, toBinary } from "@bufbuild/protobuf";
import { ClientFrameSchema, type ClientFrame } from "@waystation/protocol-bindings/v2/sync";
import { ServerFrameSchema, type ServerFrame } from "@waystation/protocol-bindings/v2/sync";
import { ErrorFrameSchema } from "@waystation/protocol-bindings/v2/common";
import { WaystationV2Socket } from "./socket";

type SocketHandler = {
  onopen?: () => void;
  onmessage?: (event: { data: ArrayBuffer }) => void;
  onclose?: (event: { wasClean: boolean; code: number; reason: string }) => void;
  onerror?: () => void;
};

class FakeWebSocket {
  static readonly CONNECTING = 0;
  static readonly OPEN = 1;
  static readonly CLOSING = 2;
  static readonly CLOSED = 3;
  static instances: FakeWebSocket[] = [];

  readyState = FakeWebSocket.CONNECTING;
  binaryType = "blob";
  handler: SocketHandler = {};
  sent: ClientFrame[] = [];

  constructor(readonly url: string | URL, readonly protocol?: string | string[]) {
    FakeWebSocket.instances.push(this);
  }

  set onopen(callback: (() => void) | null) { this.handler.onopen = callback ?? undefined; }
  set onmessage(callback: ((event: { data: ArrayBuffer }) => void) | null) { this.handler.onmessage = callback ?? undefined; }
  set onclose(callback: ((event: { wasClean: boolean; code: number; reason: string }) => void) | null) { this.handler.onclose = callback ?? undefined; }
  set onerror(callback: (() => void) | null) { this.handler.onerror = callback ?? undefined; }

  send(data: Uint8Array): void {
    this.sent.push(fromBinary(ClientFrameSchema, new Uint8Array(data)));
  }

  close(code = 1000, reason = ""): void {
    if (this.readyState === FakeWebSocket.CLOSED) return;
    this.readyState = FakeWebSocket.CLOSED;
    queueMicrotask(() => this.handler.onclose?.({ wasClean: true, code, reason }));
  }

  accept(): void {
    this.readyState = FakeWebSocket.OPEN;
    this.handler.onopen?.();
  }

  drop(code = 1006, reason = "network"): void {
    this.readyState = FakeWebSocket.CLOSED;
    queueMicrotask(() => this.handler.onclose?.({ wasClean: false, code, reason }));
  }

  emit(frame: ServerFrame): void {
    const encoded = toBinary(ServerFrameSchema, frame);
    this.handler.onmessage?.({ data: encoded.buffer.slice(encoded.byteOffset, encoded.byteOffset + encoded.byteLength) as ArrayBuffer });
  }

  cases(): string[] {
    return this.sent.map((frame) => frame.body.case ?? "");
  }
}

const originalWindow = (globalThis as { window?: unknown }).window;

function installFakes(): void {
  (globalThis as { window?: unknown }).window = {
    setTimeout: globalThis.setTimeout.bind(globalThis),
    clearTimeout: globalThis.clearTimeout.bind(globalThis),
    setInterval: globalThis.setInterval.bind(globalThis),
    clearInterval: globalThis.clearInterval.bind(globalThis),
    location: { href: "http://localhost/" },
  };
}

function restoreFakes(): void {
  if (originalWindow === undefined) delete (globalThis as { window?: unknown }).window;
  else (globalThis as { window?: unknown }).window = originalWindow;
}

function newSocket(overrides: Partial<ConstructorParameters<typeof WaystationV2Socket>[0]> = {}) {
  return new WaystationV2Socket({
    url: "/api/v1/realtime",
    deviceId: "device-1",
    WebSocketImpl: FakeWebSocket as unknown as typeof WebSocket,
    onFrame: () => undefined,
    pingIntervalMs: 0,
    reconnectMinMs: 1,
    reconnectMaxMs: 2,
    ...overrides,
  });
}

function errorFrame(code: string, message = "error", retryable = false): ServerFrame {
  return create(ServerFrameSchema, {
    body: {
      case: "error",
      value: create(ErrorFrameSchema, { code, message, retryable, requestId: "req-1" }),
    },
  });
}

function sleep(ms: number): Promise<void> {
  return new Promise((resolve) => setTimeout(resolve, ms));
}

beforeEach(() => {
  installFakes();
  FakeWebSocket.instances = [];
});

afterEach(() => {
  vi.restoreAllMocks();
  restoreFakes();
});

describe("WaystationV2Socket", () => {
  it("writes the AuthFrame first and queues a subscribe until authentication", async () => {
    const socket = newSocket({ ticket: "ticket-1" });
    void socket.connect();
    const ws = FakeWebSocket.instances[0]!;
    expect(ws.cases()).toEqual([]);

    socket.subscribe("session-1", 42n);
    expect(ws.cases()).toEqual([]);

    ws.accept();
    expect(ws.cases()).toEqual(["auth", "subscribe"]);
    const auth = ws.sent[0]!.body.value as { ticket: string; protocolVersion: string };
    expect(auth.ticket).toBe("ticket-1");
    expect(auth.protocolVersion).toBe("v2");
    // The subscription carries the requested cursor.
    const subscribe = ws.sent[1]!.body.value as { sessionId: string; afterSeq: bigint };
    expect(subscribe.sessionId).toBe("session-1");
    expect(subscribe.afterSeq).toBe(42n);
    expect(socket.isOpen()).toBe(true);
  });

  it("delivers hello and server frames to handlers", async () => {
    const frames: ServerFrame[] = [];
    const socket = newSocket({ onFrame: (frame) => frames.push(frame) });
    const handlerFrames: ServerFrame[] = [];
    socket.onEvents((frame) => handlerFrames.push(frame));
    void socket.connect();
    const ws = FakeWebSocket.instances[0]!;
    ws.accept();
    ws.emit(create(ServerFrameSchema, { body: { case: "pong", value: { serverTime: "now" } } }));
    expect(frames).toHaveLength(1);
    expect(handlerFrames).toHaveLength(1);
    expect(frames[0]!.body.case).toBe("pong");
  });

  it("resubscribes from the last applied cursor after a reconnect", async () => {
    const socket = newSocket();
    void socket.connect();
    const first = FakeWebSocket.instances[0]!;
    first.accept();
    socket.subscribe("session-1", 7n);
    first.drop();
    // The reconnect delay adds up to 250ms of jitter.
    await new Promise((resolve) => setTimeout(resolve, 350));
    const second = FakeWebSocket.instances[1]!;
    second.accept();
    const subscribes = second.sent.filter((frame) => frame.body.case === "subscribe");
    expect(subscribes).toHaveLength(1);
    expect((subscribes[0]!.body.value as { afterSeq: bigint }).afterSeq).toBe(7n);
    expect(second.cases()[0]).toBe("auth");
  });

  it("wake(force) replaces a half-open socket and resubscribes", async () => {
    const socket = newSocket();
    void socket.connect();
    const first = FakeWebSocket.instances[0]!;
    first.accept();
    socket.subscribe("session-1", 11n);
    expect(socket.isOpen()).toBe(true);

    socket.wake(true);
    const second = FakeWebSocket.instances[1]!;
    expect(second).not.toBe(first);
    second.accept();
    const subscribes = second.sent.filter((frame) => frame.body.case === "subscribe");
    expect(subscribes).toHaveLength(1);
    expect((subscribes[0]!.body.value as { afterSeq: bigint }).afterSeq).toBe(11n);
    expect(second.cases()[0]).toBe("auth");
    // The stale socket's close callback must not tear down the new connection.
    first.drop();
    expect(socket.isOpen()).toBe(true);
  });

  it("surfaces an unauthorized close", async () => {
    vi.spyOn(Math, "random").mockReturnValue(0);
    const states: Array<[string, string | undefined]> = [];
    const socket = newSocket({ onState: (state, detail) => states.push([state, detail]) });
    void socket.connect();
    const ws = FakeWebSocket.instances[0]!;
    ws.accept();
    ws.drop(1008, "auth frame required");
    await sleep(30);
    expect(states.map(([state]) => state)).toContain("online");
    expect(states.map(([state]) => state)).toContain("error");
    expect(socket.fatalError()).toMatchObject({ kind: "unauthorized", code: "close_1008" });
    // A policy close whose reason is authentication must not spin reconnects.
    expect(FakeWebSocket.instances).toHaveLength(1);
  });

  it("stops reconnecting on an unauthorized error frame", async () => {
    vi.spyOn(Math, "random").mockReturnValue(0);
    const states: Array<[string, string | undefined]> = [];
    const fatal: unknown[] = [];
    const socket = newSocket({
      onState: (state, detail) => states.push([state, detail]),
      onFatalError: (error) => fatal.push(error),
    });
    void socket.connect();
    const ws = FakeWebSocket.instances[0]!;
    ws.accept();
    ws.emit(errorFrame("unauthorized", "authentication failed"));
    ws.drop(1008, "authentication required");
    await sleep(30);
    expect(fatal).toEqual([{ kind: "unauthorized", code: "unauthorized", message: "authentication failed" }]);
    expect(socket.fatalError()).toEqual(fatal[0]);
    expect(states.at(-1)).toEqual(["error", "unauthorized"]);
    expect(FakeWebSocket.instances).toHaveLength(1);
  });

  it("treats a protocol mismatch error frame and close as terminal", async () => {
    vi.spyOn(Math, "random").mockReturnValue(0);
    const states: Array<[string, string | undefined]> = [];
    const socket = newSocket({ onState: (state, detail) => states.push([state, detail]) });
    void socket.connect();
    const ws = FakeWebSocket.instances[0]!;
    ws.accept();
    ws.emit(errorFrame("protocol_mismatch", "this server speaks waystation v2"));
    ws.drop(1008, "protocol mismatch");
    await sleep(30);
    expect(socket.fatalError()).toEqual({
      kind: "protocol_mismatch",
      code: "protocol_mismatch",
      message: "this server speaks waystation v2",
    });
    expect(states.at(-1)).toEqual(["error", "protocol_mismatch"]);
    expect(FakeWebSocket.instances).toHaveLength(1);
  });

  it("reconnects after transient 1008 closes (slow consumer and rate limit)", async () => {
    vi.spyOn(Math, "random").mockReturnValue(0);
    const socket = newSocket();
    void socket.connect();
    const first = FakeWebSocket.instances[0]!;
    first.accept();
    first.drop(1008, "slow consumer");
    await sleep(30);
    expect(socket.fatalError()).toBeNull();
    expect(FakeWebSocket.instances).toHaveLength(2);

    const second = FakeWebSocket.instances[1]!;
    second.accept();
    // A retryable rate-limit error frame is not terminal; the Server may still
    // follow it with a 1008 close, which must reconnect with backoff.
    second.emit(errorFrame("rate_limited", "too many commands; retry later", true));
    expect(socket.fatalError()).toBeNull();
    second.drop(1008, "command rate limit exceeded");
    await sleep(30);
    expect(FakeWebSocket.instances).toHaveLength(3);
    expect(socket.fatalError()).toBeNull();
  });

  it("clears the terminal state on an explicit connect retry", async () => {
    vi.spyOn(Math, "random").mockReturnValue(0);
    const socket = newSocket();
    void socket.connect();
    const first = FakeWebSocket.instances[0]!;
    first.accept();
    first.emit(errorFrame("protocol_mismatch", "mismatch"));
    expect(socket.fatalError()?.kind).toBe("protocol_mismatch");
    await sleep(20);
    expect(FakeWebSocket.instances).toHaveLength(1);

    const retry = socket.connect();
    const second = FakeWebSocket.instances[1]!;
    expect(second).toBeDefined();
    second.accept();
    await retry;
    expect(socket.fatalError()).toBeNull();
    expect(socket.isOpen()).toBe(true);
  });

  it("closes the old socket and ignores its frames when retrying after a fatal error", async () => {
    const frames: string[] = [];
    const socket = newSocket({ onFrame: (frame) => frames.push(frame.body.case ?? "") });
    void socket.connect();
    const first = FakeWebSocket.instances[0]!;
    first.accept();
    first.emit(errorFrame("unauthorized", "authentication failed"));
    expect(socket.fatalError()?.kind).toBe("unauthorized");

    const retry = socket.connect();
    expect(first.readyState).toBe(FakeWebSocket.CLOSED);
    const second = FakeWebSocket.instances[1]!;
    expect(second).toBeDefined();
    second.accept();
    await retry;
    expect(socket.isOpen()).toBe(true);
    expect(socket.fatalError()).toBeNull();

    // Frames delivered by the abandoned socket must not reach the client or
    // flip the replacement connection into a terminal error.
    const delivered = frames.length;
    first.emit(errorFrame("unauthorized", "authentication failed"));
    first.emit(errorFrame("protocol_mismatch", "stale"));
    expect(frames.length).toBe(delivered);
    expect(socket.fatalError()).toBeNull();
    expect(socket.isOpen()).toBe(true);
  });

  it("writes commands, fetches and acks when authenticated", () => {
    const socket = newSocket();
    void socket.connect();
    const ws = FakeWebSocket.instances[0]!;
    ws.accept();
    socket.fetch("session-1", 10n, 50);
    socket.ack("session-1", 9n);
    socket.sendCommand({
      commandId: "cmd-1",
      sessionId: "session-1",
      hostId: "host-1",
      harnessId: "harness-1",
      clientMessageId: "client-1",
      command: { case: "interruptSession", value: {} },
    } as never);
    expect(ws.cases()).toEqual(["auth", "fetch", "ack", "command"]);
  });

  it("closes a connecting socket on connect timeout and schedules a reconnect", async () => {
    vi.useFakeTimers();
    try {
      vi.spyOn(Math, "random").mockReturnValue(0);
      const socket = newSocket({ reconnectMinMs: 5, reconnectMaxMs: 5 });
      const pending = socket.connect();
      const timedOut = expect(pending).rejects.toThrow(/connect timeout/);
      const first = FakeWebSocket.instances[0]!;
      await vi.advanceTimersByTimeAsync(15_000);
      await timedOut;
      expect(first.readyState).toBe(FakeWebSocket.CLOSED);
      expect(socket.isOpen()).toBe(false);
      await vi.advanceTimersByTimeAsync(5);
      expect(FakeWebSocket.instances).toHaveLength(2);
      FakeWebSocket.instances[1]!.accept();
      expect(socket.isOpen()).toBe(true);
    } finally {
      vi.useRealTimers();
    }
  });

  it("shares one connect promise across concurrent connect calls", async () => {
    const socket = newSocket();
    const first = socket.connect();
    const second = socket.connect();
    expect(FakeWebSocket.instances).toHaveLength(1);
    FakeWebSocket.instances[0]!.accept();
    await Promise.all([first, second]);
    expect(socket.isOpen()).toBe(true);
  });
});
