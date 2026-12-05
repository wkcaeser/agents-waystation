// WTP v2 browser socket: one authenticated WebSocket carrying Conversation
// Event synchronization frames.
//
// The socket owns framing and reconnection only. Semantic sync (snapshot vs
// replay, gaps, pagination, command outbox) lives in SessionSyncController; the
// controller consumes this through the V2Transport interface.
//
// Wire order on every connection: auth first, then `online`, then any queued
// write. A subscribe written before the AuthFrame would make the Server close
// the socket (1008), so nothing can be written before authentication.

import { create, toBinary, fromBinary } from "@bufbuild/protobuf";
import {
  AuthFrameSchema,
  ClientAckFrameSchema,
  ClientFrameSchema,
  CommandFrameSchema,
  FetchFrameSchema,
  ServerFrameSchema,
  SubscribeFrameSchema,
  UnsubscribeFrameSchema,
  type ClientFrame,
  type CommandFrame,
  type HelloFrame,
  type ServerFrame,
} from "@waystation/protocol-bindings/v2/sync";
import { PingFrameSchema } from "@waystation/protocol-bindings/v2/common";
import type { V2ConnectionState, V2Transport } from "./sync";
import { WTP_V2_PROTOCOL_VERSION } from "./types";

const AUTH_CLOSE_CODES = new Set([1008, 4001, 4003]);

export interface V2SocketOptions {
  /** Same-origin realtime URL, for example /api/v1/realtime. */
  url: string;
  deviceId: string;
  /** One-time realtime ticket; empty for cookie-authenticated sockets. */
  ticket?: string;
  hostId?: string;
  /** Seconds between ping frames; 0 disables. */
  pingIntervalMs?: number;
  /** Reconnect backoff bounds. */
  reconnectMinMs?: number;
  reconnectMaxMs?: number;
  onFrame: (frame: ServerFrame) => void;
  onState?: (state: V2ConnectionState, detail?: string) => void;
  onHello?: (hello: HelloFrame) => void;
  /** Test seam; defaults to the global WebSocket constructor. */
  WebSocketImpl?: typeof WebSocket;
}

/**
 * Browser-side v2 transport. Not tied to React or DSH: the sync controller and
 * integration test fakes can drive it directly.
 */
export class WaystationV2Socket implements V2Transport {
  private readonly opts: V2SocketOptions;
  private readonly WebSocketCtor: typeof WebSocket;
  private ws: WebSocket | null = null;
  private state: V2ConnectionState = "offline";
  private authSent = false;
  private everAuthenticated = false;
  private closedByUser = false;
  private reconnectAttempt = 0;
  private reconnectTimer: ReturnType<typeof setTimeout> | null = null;
  private pingTimer: ReturnType<typeof setInterval> | null = null;
  private readonly queued: ClientFrame[] = [];
  private readonly frameHandlers = new Set<(frame: ServerFrame) => void>();
  private readonly stateHandlers = new Set<(state: V2ConnectionState, detail?: string) => void>();
  private readonly subscriptionCursors = new Map<string, bigint>();
  private hello: HelloFrame | null = null;
  private connectWaiter: {
    resolve: () => void;
    reject: (error: Error) => void;
    timer: ReturnType<typeof setTimeout>;
  } | null = null;
  private requestCounter = 0;

  constructor(options: V2SocketOptions) {
    this.opts = options;
    const globalCtor = (globalThis as { WebSocket?: typeof WebSocket }).WebSocket;
    const ctor = options.WebSocketImpl ?? globalCtor;
    if (typeof ctor !== "function") {
      throw new Error("WebSocket is not available in this environment");
    }
    this.WebSocketCtor = ctor;
  }

  /* ------------------------------ V2Transport ----------------------------- */

  connect(): Promise<void> {
    if (this.state === "online") return Promise.resolve();
    this.closedByUser = false;
    if (this.connectWaiter !== null) return this.waitForConnect();
    const promise = this.waitForConnect();
    this.open();
    return promise;
  }

  /**
   * Wake the transport when the page becomes visible again. A suspended mobile
   * tab can leave the socket half-open with a delayed reconnect timer; callers
   * pass force=true after a long hidden period to replace the connection so the
   * sync controllers resubscribe from their last applied cursor.
   */
  wake(force = false): void {
    if (this.closedByUser) return;
    this.reconnectAttempt = 0;
    if (force) {
      this.clearReconnect();
      this.clearPing();
      const stale = this.ws;
      // The old socket's close handler must not clobber the replacement.
      this.ws = null;
      this.authSent = false;
      if (stale !== null) {
        try {
          stale.close(1000, "resume");
        } catch {
          // Already closed.
        }
      }
      this.open();
      return;
    }
    if (this.isOpen() || this.state === "connecting") return;
    this.clearReconnect();
    this.open();
  }

  disconnect(): void {
    this.closedByUser = true;
    this.clearReconnect();
    this.clearPing();
    this.settleConnect({ error: new Error("realtime socket disconnected") });
    const socket = this.ws;
    this.ws = null;
    this.authSent = false;
    this.setState("offline");
    if (socket !== null) {
      try {
        socket.close();
      } catch {
        // Closing an already-closed socket is fine.
      }
    }
  }

  isOpen(): boolean {
    return this.state === "online" && this.ws !== null && this.ws.readyState === 1;
  }

  subscribe(sessionId: string, afterSeq: bigint): void {
    this.subscriptionCursors.set(sessionId, afterSeq);
    this.write(create(ClientFrameSchema, {
      requestId: this.nextRequestId(),
      body: {
        case: "subscribe",
        value: create(SubscribeFrameSchema, { sessionId, afterSeq }),
      },
    }));
  }

  unsubscribe(sessionId: string): void {
    this.subscriptionCursors.delete(sessionId);
    this.write(create(ClientFrameSchema, {
      requestId: this.nextRequestId(),
      body: {
        case: "unsubscribe",
        value: create(UnsubscribeFrameSchema, { sessionId }),
      },
    }));
  }

  fetch(sessionId: string, beforeSeq: bigint, limit: number, cursor = ""): void {
    this.write(create(ClientFrameSchema, {
      requestId: this.nextRequestId(),
      body: {
        case: "fetch",
        value: create(FetchFrameSchema, { sessionId, beforeSeq, limit, cursor }),
      },
    }));
  }

  ack(sessionId: string, seq: bigint): void {
    this.write(create(ClientFrameSchema, {
      requestId: this.nextRequestId(),
      body: {
        case: "ack",
        value: create(ClientAckFrameSchema, { sessionId, seq }),
      },
    }));
  }

  sendCommand(command: CommandFrame): void {
    this.write(create(ClientFrameSchema, {
      requestId: this.nextRequestId(),
      body: {
        case: "command",
        value: create(CommandFrameSchema, {
          commandId: command.commandId,
          sessionId: command.sessionId,
          hostId: command.hostId,
          harnessId: command.harnessId,
          clientMessageId: command.clientMessageId,
          command: command.command,
        }),
      },
    }));
  }

  onEvents(handler: (frame: ServerFrame) => void): () => void {
    this.frameHandlers.add(handler);
    return () => this.frameHandlers.delete(handler);
  }

  onState(handler: (state: V2ConnectionState, detail?: string) => void): () => void {
    this.stateHandlers.add(handler);
    handler(this.state);
    return () => this.stateHandlers.delete(handler);
  }

  /** The hello frame negotiated on this connection, if any. */
  helloFrame(): HelloFrame | null {
    return this.hello;
  }

  /* -------------------------------- socket -------------------------------- */

  private open(): void {
    this.setState("connecting");
    const url = new URL(this.opts.url, typeof location === "undefined" ? "http://localhost/" : location.href);
    url.protocol = url.protocol === "https:" ? "wss:" : "ws:";
    let socket: WebSocket;
    try {
      socket = new this.WebSocketCtor(url.toString(), "waystation.v2");
    } catch (error) {
      this.settleConnect({ error: error instanceof Error ? error : new Error(String(error)) });
      this.setState("error", String(error));
      this.scheduleReconnect();
      return;
    }
    this.ws = socket;
    socket.binaryType = "arraybuffer";
    socket.onopen = () => {
      this.reconnectAttempt = 0;
      this.authSent = false;
      // Auth must be the first frame on the wire.
      this.write(create(ClientFrameSchema, {
        requestId: this.nextRequestId(),
        body: {
          case: "auth",
          value: create(AuthFrameSchema, {
            ticket: this.opts.ticket ?? "",
            deviceId: this.opts.deviceId,
            protocolVersion: WTP_V2_PROTOCOL_VERSION,
            ...(this.opts.hostId !== undefined && this.opts.hostId !== "" ? { hostId: this.opts.hostId } : {}),
          }),
        },
      }));
      this.authSent = true;
      this.setState("online");
      this.settleConnect({ resolve: true });
      this.startPing();
      // A reconnect must re-subscribe from the last applied cursor; the first
      // connection only flushes frames written while connecting (which already
      // includes any subscribe call made before auth).
      if (this.everAuthenticated) {
        for (const [sessionId, afterSeq] of this.subscriptionCursors) {
          this.write(create(ClientFrameSchema, {
            requestId: this.nextRequestId(),
            body: { case: "subscribe", value: create(SubscribeFrameSchema, { sessionId, afterSeq }) },
          }));
        }
      } else {
        this.everAuthenticated = true;
      }
      this.flushQueued();
    };
    socket.onmessage = (event: MessageEvent) => {
      if (!(event.data instanceof ArrayBuffer)) return;
      let frame: ServerFrame;
      try {
        frame = fromBinary(ServerFrameSchema, new Uint8Array(event.data));
      } catch (error) {
        this.setState("error", error instanceof Error ? error.message : "invalid server frame");
        return;
      }
      if (frame.body.case === "hello") {
        this.hello = frame.body.value;
        this.opts.onHello?.(frame.body.value);
      }
      this.opts.onFrame(frame);
      for (const handler of this.frameHandlers) handler(frame);
    };
    socket.onerror = () => {
      if (this.ws !== socket) return;
      this.setState("error", "websocket error");
    };
    socket.onclose = (event: CloseEvent) => {
      if (this.ws !== socket) return;
      this.ws = null;
      this.authSent = false;
      this.clearPing();
      this.settleConnect({ error: new Error(`realtime socket closed (${event.code})`) });
      if (this.closedByUser) return;
      const unauthorized = AUTH_CLOSE_CODES.has(event.code);
      this.setState(unauthorized ? "error" : "offline", unauthorized ? "unauthorized" : event.reason || undefined);
      this.scheduleReconnect();
    };
  }

  private write(frame: ClientFrame): void {
    // Frame order guarantee: only the auth frame may precede authentication.
    if (!this.authSent && frame.body.case !== "auth") {
      this.queued.push(frame);
      return;
    }
    const socket = this.ws;
    if (socket === null || socket.readyState !== 1) {
      this.queued.push(frame);
      return;
    }
    try {
      socket.send(toBinary(ClientFrameSchema, frame));
    } catch (error) {
      this.queued.push(frame);
      this.setState("error", error instanceof Error ? error.message : "frame write failed");
    }
  }

  private flushQueued(): void {
    if (!this.authSent) return;
    const pending = this.queued.splice(0, this.queued.length);
    for (const frame of pending) this.write(frame);
  }

  private startPing(): void {
    const interval = this.opts.pingIntervalMs ?? 20_000;
    if (interval <= 0) return;
    this.clearPing();
    this.pingTimer = setInterval(() => {
      if (!this.isOpen()) return;
      this.write(create(ClientFrameSchema, {
        requestId: this.nextRequestId(),
        body: { case: "ping", value: create(PingFrameSchema, {}) },
      }));
    }, interval);
  }

  private clearPing(): void {
    if (this.pingTimer !== null) {
      clearInterval(this.pingTimer);
      this.pingTimer = null;
    }
  }

  private scheduleReconnect(): void {
    if (this.closedByUser) return;
    this.clearReconnect();
    const min = this.opts.reconnectMinMs ?? 500;
    const max = this.opts.reconnectMaxMs ?? 30_000;
    const delay = Math.min(max, min * 2 ** this.reconnectAttempt) + Math.random() * 250;
    this.reconnectAttempt += 1;
    this.reconnectTimer = setTimeout(() => {
      this.reconnectTimer = null;
      if (this.closedByUser) return;
      this.open();
    }, delay);
  }

  private clearReconnect(): void {
    if (this.reconnectTimer !== null) {
      clearTimeout(this.reconnectTimer);
      this.reconnectTimer = null;
    }
  }

  private setState(state: V2ConnectionState, detail?: string): void {
    if (this.state === state) return;
    this.state = state;
    for (const handler of this.stateHandlers) handler(state, detail);
    this.opts.onState?.(state, detail);
  }

  private waitForConnect(): Promise<void> {
    if (this.state === "online") return Promise.resolve();
    return new Promise<void>((resolve, reject) => {
      const timer = setTimeout(() => {
        this.connectWaiter = null;
        reject(new Error("realtime connect timeout"));
      }, 15_000);
      this.connectWaiter = { resolve, reject, timer };
    });
  }

  private settleConnect(outcome: { resolve?: boolean; error?: Error }): void {
    const waiter = this.connectWaiter;
    if (waiter === null) return;
    this.connectWaiter = null;
    clearTimeout(waiter.timer);
    if (outcome.error !== undefined) waiter.reject(outcome.error);
    else waiter.resolve();
  }

  private nextRequestId(): string {
    this.requestCounter += 1;
    return `v2_${Date.now()}_${this.requestCounter}`;
  }
}
