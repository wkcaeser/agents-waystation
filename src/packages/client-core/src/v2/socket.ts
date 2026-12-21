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
import { PingFrameSchema, type ErrorFrame } from "@waystation/protocol-bindings/v2/common";
import type { V2ConnectionState, V2Transport } from "./sync";
import { WTP_V2_PROTOCOL_VERSION } from "./types";

/** State detail emitted for a fatal authentication rejection. */
export const V2_UNAUTHORIZED_DETAIL = "unauthorized";
/** State detail emitted when the Server rejects the protocol version. */
export const V2_PROTOCOL_MISMATCH_DETAIL = "protocol_mismatch";

export type V2FatalErrorKind = "unauthorized" | "protocol_mismatch";

export interface V2FatalError {
  readonly kind: V2FatalErrorKind;
  /** Server error frame code, or `close_<code>` when only a close was seen. */
  readonly code: string;
  readonly message: string;
}

/**
 * Error-frame codes that mean the connection cannot be recovered by simply
 * reconnecting. Anything else (rate limiting, slow consumer, invalid frame on
 * one request, internal errors) follows the normal reconnect/backoff path.
 */
const FATAL_AUTH_ERROR_CODES: ReadonlySet<string> = new Set([
  "unauthorized",
  "unauthenticated",
  "auth_required",
  "authentication_failed",
]);
const FATAL_PROTOCOL_ERROR_CODES: ReadonlySet<string> = new Set(["protocol_mismatch"]);

/** Legacy custom close codes (pre-1008 style) that explicitly mean auth failed. */
const LEGACY_AUTH_CLOSE_CODES: ReadonlySet<number> = new Set([4001, 4003]);

function normalizeErrorCode(value: string): string {
  return value.trim().toLowerCase();
}

/**
 * Classify a WebSocket close. The Server reuses 1008 (policy violation) for
 * authentication/protocol failures, command rate limiting and slow consumers,
 * so only the reason text can distinguish a terminal auth/protocol rejection
 * from a transient close that should reconnect with backoff.
 */
export function classifyV2Close(code: number, reason: string): V2FatalError | null {
  const text = reason.trim().toLowerCase();
  if (LEGACY_AUTH_CLOSE_CODES.has(code)) {
    return { kind: "unauthorized", code: `close_${code}`, message: reason || "authentication failed" };
  }
  if (code !== 1008) return null;
  if (text.includes("protocol") && (text.includes("mismatch") || text.includes("version") || text.includes("unsupported"))) {
    return { kind: "protocol_mismatch", code: "close_1008", message: reason || "protocol mismatch" };
  }
  if (
    text.includes("auth") ||
    text.includes("unauthor") ||
    text.includes("ticket") ||
    text.includes("login") ||
    text.includes("credential")
  ) {
    return { kind: "unauthorized", code: "close_1008", message: reason || "authentication failed" };
  }
  // Command rate limit, slow consumer, or any other policy close: transient.
  return null;
}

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
  /** Fired once when a fatal auth/protocol rejection stops reconnection. */
  onFatalError?: (error: V2FatalError) => void;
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
  private stateDetail: string | undefined;
  private authSent = false;
  private everAuthenticated = false;
  private closedByUser = false;
  private terminalErrorValue: V2FatalError | null = null;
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
  private connectPromise: Promise<void> | null = null;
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
    // An explicit connect/retry clears a previous fatal rejection; otherwise
    // the socket would stay terminal forever after login succeeds.
    if (this.terminalErrorValue !== null) {
      this.terminalErrorValue = null;
      this.reconnectAttempt = 0;
    }
    // Replace any pending backoff timer with an immediate explicit attempt.
    this.clearReconnect();
    // Drop any previous socket (for example one the Server has not closed yet
    // after a fatal error frame). Detaching it first means its close handler
    // cannot clobber the replacement and its message handler cannot deliver
    // stale frames into the new connection.
    if (this.ws !== null) {
      const previous = this.ws;
      this.ws = null;
      this.authSent = false;
      this.clearPing();
      try {
        previous.close(1000, "reconnect");
      } catch {
        // Already closed.
      }
    }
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
    // A fatal auth/protocol rejection must not be retried by visibility wake.
    if (this.terminalErrorValue !== null) return;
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
    this.terminalErrorValue = null;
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
    handler(this.state, this.stateDetail);
    return () => this.stateHandlers.delete(handler);
  }

  /** The hello frame negotiated on this connection, if any. */
  helloFrame(): HelloFrame | null {
    return this.hello;
  }

  /** The fatal auth/protocol rejection that stopped reconnection, if any. */
  fatalError(): V2FatalError | null {
    return this.terminalErrorValue;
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
      if (this.ws !== socket) return;
      this.terminalErrorValue = null;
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
      if (this.ws !== socket) return;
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
      if (frame.body.case === "error") {
        this.observeErrorFrame(frame.body.value);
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
      if (this.terminalErrorValue !== null) {
        // A fatal error frame already stopped the loop; the Server closing the
        // socket afterwards must not schedule a reconnect.
        this.clearReconnect();
        return;
      }
      const fatal = classifyV2Close(event.code, event.reason);
      if (fatal !== null) {
        this.markFatal(fatal.kind, fatal.code, fatal.message);
        return;
      }
      this.setState("offline", event.reason || undefined);
      this.scheduleReconnect();
    };
  }

  private observeErrorFrame(frame: ErrorFrame): void {
    const code = normalizeErrorCode(frame.code);
    if (FATAL_AUTH_ERROR_CODES.has(code)) {
      this.markFatal("unauthorized", code, frame.message || "authentication failed");
      return;
    }
    if (FATAL_PROTOCOL_ERROR_CODES.has(code)) {
      this.markFatal("protocol_mismatch", code, frame.message || "protocol mismatch");
      return;
    }
    // Non-fatal error frames (rate_limited, invalid_frame, host_offline, ...)
    // keep the normal retry/reconnect path; only fatal rejections stop it.
  }

  private markFatal(kind: V2FatalErrorKind, code: string, message: string): void {
    if (this.terminalErrorValue !== null) return;
    const info: V2FatalError = { kind, code, message };
    this.terminalErrorValue = info;
    this.clearReconnect();
    this.reconnectAttempt = 0;
    this.clearPing();
    const error = new Error(message || code) as Error & { code?: string };
    error.code = code;
    this.settleConnect({ error });
    this.setState("error", kind === "unauthorized" ? V2_UNAUTHORIZED_DETAIL : V2_PROTOCOL_MISMATCH_DETAIL);
    this.opts.onFatalError?.(info);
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
    if (this.terminalErrorValue !== null) return;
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
    if (this.state === state && this.stateDetail === detail) return;
    this.state = state;
    this.stateDetail = detail;
    for (const handler of this.stateHandlers) handler(state, detail);
    this.opts.onState?.(state, detail);
  }

  private waitForConnect(): Promise<void> {
    if (this.state === "online") return Promise.resolve();
    if (this.connectPromise !== null) return this.connectPromise;
    const promise = new Promise<void>((resolve, reject) => {
      const timer = setTimeout(() => {
        if (this.connectWaiter === null || this.connectWaiter.timer !== timer) return;
        this.connectWaiter = null;
        this.connectPromise = null;
        // A half-open/connecting socket that never opened must not stay as
        // `this.ws` forever with no retry: drop it and let the socket's own
        // reconnect loop own the next attempt.
        const stale = this.ws;
        this.ws = null;
        this.authSent = false;
        this.clearPing();
        if (stale !== null) {
          try {
            stale.close(1000, "connect timeout");
          } catch {
            // Already closed.
          }
        }
        this.setState("offline", "connect timeout");
        this.scheduleReconnect();
        reject(new Error("realtime connect timeout"));
      }, 15_000);
      this.connectWaiter = { resolve, reject, timer };
    });
    this.connectPromise = promise;
    return promise;
  }

  private settleConnect(outcome: { resolve?: boolean; error?: Error }): void {
    const waiter = this.connectWaiter;
    if (waiter === null) return;
    this.connectWaiter = null;
    this.connectPromise = null;
    clearTimeout(waiter.timer);
    if (outcome.error !== undefined) waiter.reject(outcome.error);
    else waiter.resolve();
  }

  private nextRequestId(): string {
    this.requestCounter += 1;
    return `v2_${Date.now()}_${this.requestCounter}`;
  }
}
