// Behavioural tests for the v2 browser socket: auth-first ordering, queued
// writes, reconnect re-subscription and frame dispatch. The fake WebSocket
// decodes the real protobuf frames so assertions cover the wire format.

import { afterEach, beforeEach, describe, expect, it } from "vitest";
import { create, fromBinary, toBinary } from "@bufbuild/protobuf";
import { ClientFrameSchema, type ClientFrame } from "@waystation/protocol-bindings/v2/sync";
import { ServerFrameSchema, type ServerFrame } from "@waystation/protocol-bindings/v2/sync";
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

beforeEach(() => {
  installFakes();
  FakeWebSocket.instances = [];
});

afterEach(() => {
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
    const states: string[] = [];
    const socket = newSocket({ onState: (state) => states.push(state) });
    void socket.connect();
    const ws = FakeWebSocket.instances[0]!;
    ws.accept();
    ws.drop(1008, "auth frame required");
    await new Promise((resolve) => setTimeout(resolve, 5));
    expect(states).toContain("online");
    expect(states).toContain("error");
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
});
