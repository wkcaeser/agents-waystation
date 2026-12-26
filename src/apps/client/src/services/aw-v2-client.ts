// Shared WTP v2 browser transport for the fused client (protocol v2).
//
// One authenticated WebSocket carries every open session. The client-core
// `SessionSyncController` is per-session, so this module provides:
//
//   * `SharedV2Transport`  - connect/state/frame fan-out over one
//     `WaystationV2Socket`, plus a test seam (`transport`) so unit tests drive
//     the registry with a fake `V2Transport` instead of a real socket;
//   * `SessionScopedTransport` - per-session facade handed to one controller.
//     Client-core already filters snapshot/events/fetch_result/resync by
//     session id; the facade makes that explicit and drops other sessions'
//     frames before they reach a controller. `command_result` frames carry only
//     `command_id` (no session id) and are safe to pass to every controller
//     because each controller matches them against its own outbox.
//     `error` frames carry no session id either, so they are delivered to every
//     open controller; a protocol/transport failure is connection-scoped.
//   * `AwV2Client`         - controller registry, command correlation and the
//     `create_session` command. A draft session has no controller yet, so the
//     create round-trip and its acceptance/terminal states must be observed on
//     the shared connection.
//
// REST keeps using the single `AwClient` instance from `aw-client.ts`; this
// module never builds a second HTTP client. Only the device id logic is
// mirrored from `AwClientImpl.deviceId()` (it is private there) so the v2
// socket presents the same device identity as the v1 socket would.

import { create } from "@bufbuild/protobuf";
import {
  CommandFrameSchema,
  CreateSessionSchema,
  SessionAccessSchema,
  type CommandFrame,
  type ServerFrame,
} from "@waystation/protocol-bindings/v2/sync";
import type { CommandResultFrame, ErrorFrame } from "@waystation/protocol-bindings/v2/common";
import {
  SessionSyncController,
  WaystationV2Socket,
  V2_PROTOCOL_MISMATCH_DETAIL,
  V2_UNAUTHORIZED_DETAIL,
  type SessionSyncOptions,
  type V2ConnectionState,
  type V2FrameHandler,
  type V2StateHandler,
  type V2Transport,
} from "@waystation/client-core";
import { t } from "../i18n";
import { AW_AUTH_UNVERIFIED_CODE } from "./aw-client";
import type { AwClient, AwHost, AwHostHarness, AwSessionRow } from "./aw-client";

/* -------------------------------------------------------------------------- */
/* Constants                                                                  */
/* -------------------------------------------------------------------------- */

/** Same localStorage key scheme as `AwClientImpl.deviceId()`. */
const DEVICE_ID_KEY = "waystation.deviceId";
/** Default realtime endpoint: same-origin, cookie-authenticated WTP v2. */
export const DEFAULT_V2_REALTIME_URL = "/api/v1/realtime";
/** A turn can legitimately run for a long time; the command outbox must not
 *  declare it `uncertain` after the default 30s. Terminal delivery is still
 *  bounded (six hours) so a dead turn cannot leak a waiter forever. */
const DEFAULT_COMMAND_TIMEOUT_MS = 6 * 60 * 60 * 1000;
const DEFAULT_ACCEPT_TIMEOUT_MS = 20_000;
const DEFAULT_CREATE_RESOLVE_TIMEOUT_MS = 60_000;
const DEFAULT_CREATE_POLL_MS = 400;
/** Status checks and confirmed stop/takeover actions are user actions; bound both. */
export const SESSION_ACCESS_TIMEOUT_MS = 20_000;
const MAX_CACHED_COMMAND_RESULTS = 256;
/**
 * Single deadline covering the whole socket preparation (`beforeConnect` plus
 * device-id resolution) before building a socket. `ensureAuth` may take one
 * 8s probe plus one 8s refresh, so 20s lets a slow-but-live auth cycle finish
 * while still bounding a hung preparation; failures are retried with backoff.
 */
export const V2_CONNECT_PREPARE_TIMEOUT_MS = 20_000;
/** Total deadline for one auth-recovery verification (`ensureAuth` + `me`). */
export const V2_AUTH_RECOVERY_VERIFY_TIMEOUT_MS = 8_000;
/** Error-frame codes that trigger the single auth-refresh recovery path. */
const AUTH_ERROR_CODES: ReadonlySet<string> = new Set([
  "unauthorized",
  "unauthenticated",
  "auth_required",
  "authentication_failed",
]);

/** Server command states that mean "the request was written and admitted". */
const COMMAND_ACCEPT_STATES: ReadonlySet<string> = new Set([
  "accepted",
  "running",
  "succeeded",
  "failed",
  "expired",
  "result_unknown",
]);
const COMMAND_TERMINAL_STATES: ReadonlySet<string> = new Set(["succeeded", "result_unknown"]);
const COMMAND_FAILURE_STATES: ReadonlySet<string> = new Set(["failed", "expired"]);

/**
 * Run a connection-preparation step with a hard deadline. A hung auth probe
 * must not pin `SharedV2Transport.connection` forever: the promise rejects so
 * the connection attempt fails, clears, and can be retried later.
 */
export function runWithConnectTimeout<T>(
  operation: () => Promise<T> | T,
  timeoutMs: number,
  label: string,
): Promise<T> {
  return new Promise<T>((resolve, reject) => {
    let settled = false;
    const timer = setTimeout(() => {
      if (settled) return;
      settled = true;
      reject(new Error(`${label} timed out after ${timeoutMs}ms`));
    }, timeoutMs);
    Promise.resolve().then(operation).then(
      (value) => {
        if (settled) return;
        settled = true;
        clearTimeout(timer);
        resolve(value);
      },
      (error: unknown) => {
        if (settled) return;
        settled = true;
        clearTimeout(timer);
        reject(error);
      },
    );
  });
}

/* -------------------------------------------------------------------------- */
/* Public types                                                               */
/* -------------------------------------------------------------------------- */

export interface AwV2ClientOptions {
  /** Same-origin realtime URL. Defaults to `/api/v1/realtime`. */
  url?: string;
  /** One-time ticket; empty for cookie-authenticated same-origin sockets. */
  ticket?: string;
  hostId?: string;
  /** Explicit device id; otherwise the account-scoped localStorage id is used. */
  deviceId?: string;
  /** Test seam: resolve the device id without calling `/auth/me`. */
  deviceIdProvider?: () => Promise<string>;
  WebSocketImpl?: typeof WebSocket;
  pingIntervalMs?: number;
  reconnectMinMs?: number;
  reconnectMaxMs?: number;
  /** Refresh the auth cookie before opening/reopening the realtime socket. */
  beforeConnect?: () => Promise<void> | void;
  /** Single deadline for beforeConnect + device-id preparation. Default 20s. */
  connectPrepareTimeoutMs?: number;
  /** Extra SessionSyncController options (timeouts, limits, factories, ...). */
  controller?: Omit<SessionSyncOptions, "transport">;
  /** Deadline for a command to be admitted (accepted/running). Default 20s. */
  acceptTimeoutMs?: number;
  /**
   * Test seam: use this transport instead of opening a WebSocket. The injected
   * transport owns connect/state and is bridged exactly like the socket.
   */
  transport?: V2Transport;
  /**
   * Override the terminal-unauthorized redirect (defaults to
   * `/login?next=<current path>` with the `__AW_REDIRECTING__` guard).
   */
  redirectToLogin?: () => void;
  /** Observe terminal auth/protocol failures after recovery has stopped. */
  onTerminalError?: (error: AwV2TerminalError) => void;
}

export type AwV2TerminalErrorKind = "unauthorized" | "protocol_mismatch";

export interface AwV2TerminalError {
  readonly kind: AwV2TerminalErrorKind;
  readonly code: string;
  readonly message: string;
}

/** Normalized `command_result` state used by the session projection. */
export interface AwV2CommandResult {
  readonly commandId: string;
  readonly state: string;
  readonly errorCode: string;
  readonly errorMessage: string;
  readonly resultJson: string;
}

/** A failed command (rejected/expired) or an acceptance timeout. */
export class AwV2CommandError extends Error {
  readonly code: string;
  readonly commandId: string;
  readonly state: string;

  constructor(message: string, options: { commandId: string; state: string; code: string }) {
    super(message);
    this.name = "AwV2CommandError";
    this.code = options.code;
    this.commandId = options.commandId;
    this.state = options.state;
  }
}

/** The v2 realtime connection is not open, so a frame cannot be written. */
export class AwV2OfflineError extends Error {
  readonly code = "offline";

  constructor(message = t("实时连接尚未建立，请稍后重试。", "The realtime connection is not ready yet. Try again.")) {
    super(message);
    this.name = "AwV2OfflineError";
  }
}

/** One registered per-session sync controller. */
export interface AwV2SessionEntry {
  readonly sessionId: string;
  readonly controller: SessionSyncController;
  /** Tear down the controller and its scoped transport registration. */
  dispose(): void;
}

export interface AwV2OpenSessionOptions {
  afterSeq?: bigint | number;
  timeoutMs?: number;
}

export interface AwV2CreateSessionInput {
  initialText: string;
  cwd?: string;
  model?: string;
  reasoningEffort?: string;
  permissionMode?: string;
  attachmentIds?: string[];
  /** Explicit target; otherwise the first online create-capable harness wins. */
  hostId?: string;
  harnessId?: string;
  /** Optimistic-echo identity; becomes the wire `client_message_id`. */
  clientMessageId?: string;
  commandId?: string;
  /** Session ids the caller already knows; used to disambiguate the new row. */
  knownSessionIds?: Iterable<string>;
  acceptTimeoutMs?: number;
  resolveTimeoutMs?: number;
  pollIntervalMs?: number;
}

export interface AwV2CreatedSession {
  readonly sessionId: string;
  readonly commandId: string;
}

export type AwV2SessionAccessStatus = "available" | "occupied" | "unknown" | "unsupported";
export type AwV2SessionAccessOwner = "local" | "external";

/** Parsed `result_json` of a successful `session_access` command. */
export interface AwV2SessionAccess {
  readonly status: AwV2SessionAccessStatus;
  readonly owner?: AwV2SessionAccessOwner;
  readonly takeoverToken?: string;
  /** A verified local stop ended the task but external activity is unconfirmed. */
  readonly released?: boolean;
}

export interface AwV2SessionAccessOptions {
  /**
   * Empty checks the current owner status. A non-empty token from a prior
   * status result confirms a stop/takeover of that owner; it is never replayed
   * automatically.
   */
  readonly takeoverToken?: string;
  readonly timeoutMs?: number;
}

/**
 * Parse a successful session-access result. Any malformed/unknown payload is
 * reported as `unknown` (never as `available`) so the UI cannot claim a lock
 * was released when the server did not say so.
 */
export function parseSessionAccessResult(resultJson: string): AwV2SessionAccess {
  let parsed: unknown;
  try {
    parsed = JSON.parse(resultJson) as unknown;
  } catch {
    return { status: "unknown", takeoverToken: "", released: false };
  }
  if (parsed === null || typeof parsed !== "object" || Array.isArray(parsed)) {
    return { status: "unknown", takeoverToken: "", released: false };
  }
  const record = parsed as Record<string, unknown>;
  const rawStatus = typeof record.status === "string" ? record.status.trim().toLowerCase() : "";
  const status: AwV2SessionAccessStatus =
    rawStatus === "available" || rawStatus === "occupied" || rawStatus === "unknown" || rawStatus === "unsupported"
      ? rawStatus
      : "unknown";
  const rawOwner = typeof record.owner === "string" ? record.owner.trim().toLowerCase() : "";
  const owner: AwV2SessionAccessOwner | undefined =
    rawOwner === "local" || rawOwner === "external" ? rawOwner : undefined;
  const takeoverToken = typeof record.takeoverToken === "string" ? record.takeoverToken : "";
  const released = record.released === true;
  return {
    status,
    ...(owner === undefined ? {} : { owner }),
    takeoverToken,
    released,
  };
}

/* -------------------------------------------------------------------------- */
/* Small helpers                                                              */
/* -------------------------------------------------------------------------- */

function uuid(): string {
  const cryptoRef = globalThis.crypto as Crypto | undefined;
  if (cryptoRef && typeof cryptoRef.randomUUID === "function") return cryptoRef.randomUUID();
  return `id_${Date.now().toString(36)}_${Math.random().toString(36).slice(2, 10)}`;
}

function sleep(ms: number): Promise<void> {
  return new Promise((resolve) => setTimeout(resolve, ms));
}

function normalizePath(value: string): string {
  return value.replace(/\\/g, "/").replace(/\/+$/, "").toLowerCase();
}

function samePath(left: string, right: string): boolean {
  if (left === "" || right === "") return true;
  return normalizePath(left) === normalizePath(right);
}

function sessionIdFromResultJson(resultJson: string): string {
  if (!resultJson) return "";
  try {
    const parsed = JSON.parse(resultJson) as unknown;
    if (parsed === null || typeof parsed !== "object" || Array.isArray(parsed)) return "";
    const record = parsed as Record<string, unknown>;
    const value = record.sessionId ?? record.session_id ?? record.sessionID;
    return typeof value === "string" ? value.trim() : "";
  } catch {
    return "";
  }
}

function normalizeCommandResult(frame: CommandResultFrame): AwV2CommandResult {
  return {
    commandId: frame.commandId,
    state: (frame.state || "unknown").trim().toLowerCase(),
    errorCode: frame.errorCode,
    errorMessage: frame.errorMessage,
    resultJson: frame.resultJson,
  };
}

function errorCodeOf(error: unknown): string {
  if (error === null || typeof error !== "object") return "";
  const code = (error as { code?: unknown }).code;
  return typeof code === "string" ? code.trim() : "";
}

/**
 * True only for an actual authentication rejection. Network failures, HTTP
 * 5xx/429 and other transport errors leave the session's auth state unknown,
 * so they must not be converted into a terminal logout.
 */
function isAuthFailure(error: unknown): boolean {
  if (error === null || typeof error !== "object") return false;
  const record = error as { name?: unknown; code?: unknown; status?: unknown };
  const code = typeof record.code === "string" ? record.code.trim().toLowerCase() : "";
  // A 401 whose refresh step failed transiently is not a confirmed rejection.
  if (code === AW_AUTH_UNVERIFIED_CODE) return false;
  if (record.name === "AwAuthError") return true;
  if (record.status === 401 || record.code === 401) return true;
  return AUTH_ERROR_CODES.has(code);
}

/** Default terminal-auth navigation; mirrors the boot checkSession redirect. */
function defaultRedirectToLogin(): void {
  const global = globalThis as Record<string, unknown>;
  if (global.__AW_REDIRECTING__ === true) return;
  try {
    if (typeof location === "undefined" || typeof location.replace !== "function") return;
    global.__AW_REDIRECTING__ = true;
    const next = location.pathname + location.search;
    location.replace("/login?next=" + encodeURIComponent(next));
  } catch {
    // Non-browser test environment: no navigation is possible.
  }
}

function commandErrorFrom(result: AwV2CommandResult): AwV2CommandError {
  const code = result.errorCode || "protocol_error";
  const message = result.errorMessage || `command ${result.commandId} ${result.state}`;
  return new AwV2CommandError(message, { commandId: result.commandId, state: result.state, code });
}

function timer(callback: () => void, ms: number): ReturnType<typeof setTimeout> {
  const handle = setTimeout(callback, Math.max(1, Math.trunc(ms)));
  // Node (unit tests) keeps the event loop alive for pending timers; a leaked
  // long command waiter must not block process exit there.
  const unref = (handle as unknown as { unref?: () => void }).unref;
  if (typeof unref === "function") unref.call(handle);
  return handle;
}

/* -------------------------------------------------------------------------- */
/* Device identity                                                            */
/* -------------------------------------------------------------------------- */

/**
 * Read (or mint) the account-scoped device id the v1 client would use.
 * Mirrors `AwClientImpl.deviceId()`; the legacy global key is only a fallback
 * so an existing installation keeps its identity.
 *
 * @param accountId - signed-in account id (`""` when unknown).
 */
export function resolveV2DeviceId(accountId: string): string {
  const accountKey = accountId !== "" ? `${DEVICE_ID_KEY}:${accountId}` : "";
  const keys = accountKey !== "" ? [accountKey, DEVICE_ID_KEY] : [DEVICE_ID_KEY];
  let stored = "";
  for (const key of keys) {
    try {
      stored = (globalThis.localStorage?.getItem(key) ?? "").trim();
    } catch {
      stored = "";
    }
    if (stored !== "") {
      // Promote a legacy global id to the account-scoped key so both clients
      // converge on one device identity.
      if (accountKey !== "" && key !== accountKey) {
        try {
          globalThis.localStorage?.setItem(accountKey, stored);
        } catch {
          // Private-mode storage failures are harmless.
        }
      }
      return stored;
    }
  }
  const generated = uuid();
  try {
    globalThis.localStorage?.setItem(accountKey !== "" ? accountKey : DEVICE_ID_KEY, generated);
  } catch {
    // The Server re-provisions unknown viewer devices on connect.
  }
  return generated;
}

/* -------------------------------------------------------------------------- */
/* Shared transport                                                           */
/* -------------------------------------------------------------------------- */

interface SharedTransportOptions {
  url?: string;
  beforeConnect?: () => Promise<void> | void;
  /** Single deadline for beforeConnect + device-id preparation. Default 20s. */
  connectPrepareTimeoutMs?: number;
  ticket?: string;
  hostId?: string;
  deviceId?: string;
  WebSocketImpl?: typeof WebSocket;
  pingIntervalMs?: number;
  reconnectMinMs?: number;
  reconnectMaxMs?: number;
}

/**
 * Fan-out transport over exactly one WTP v2 connection. Registered handlers
 * (one per session-scoped facade) see every inbound frame; the scoped facade
 * decides what its controller may observe.
 */
export class SharedV2Transport implements V2Transport {
  private readonly options: SharedTransportOptions;
  private readonly deviceIdProvider: () => Promise<string>;
  private readonly frameHandlers = new Set<V2FrameHandler>();
  private readonly stateHandlers = new Set<V2StateHandler>();
  private inner: V2Transport | null = null;
  private injectedTransport: V2Transport | undefined;
  private socket: WaystationV2Socket | null = null;
  private bridged = false;
  private connection: Promise<void> | null = null;
  /**
   * Bumped whenever a connection attempt is abandoned (disconnect or a failed
   * try). A stale preparation that resolves later checks this generation and
   * never installs its socket or resolves as the live connection.
   */
  private connectGeneration = 0;
  private state: V2ConnectionState = "offline";
  private stateDetail: string | undefined;

  constructor(options: SharedTransportOptions & { deviceIdProvider: () => Promise<string> }) {
    this.options = options;
    this.deviceIdProvider = options.deviceIdProvider;
  }

  /** Test-only construction over an injected transport. */
  static overTransport(
    transport: V2Transport,
    options: Omit<SharedTransportOptions, "deviceIdProvider"> = {},
  ): SharedV2Transport {
    const shared = new SharedV2Transport({ ...options, deviceIdProvider: () => Promise.resolve("fake-device") });
    shared.injectedTransport = transport;
    return shared;
  }

  /* ------------------------------ V2Transport ----------------------------- */

  connect(): Promise<void> {
    if (this.isOpen()) return Promise.resolve();
    if (this.connection !== null) return this.connection;
    const generation = this.connectGeneration;
    const run = (async (): Promise<void> => {
      try {
        if (this.inner === null) {
          const created = this.injectedTransport ?? (await this.createSocket(generation));
          if (generation !== this.connectGeneration) {
            throw new Error("realtime connection was superseded");
          }
          this.inner = created;
          // Assign the real socket only after the generation check: a stale
          // preparation that lost a disconnect/reconnect race must never
          // overwrite the live socket used by wake()/helloFrame().
          if (this.injectedTransport === undefined && created instanceof WaystationV2Socket) {
            this.socket = created;
          }
          this.bridge(this.inner);
        }
        if (generation !== this.connectGeneration) {
          throw new Error("realtime connection was superseded");
        }
        await this.inner.connect();
        if (generation !== this.connectGeneration) {
          throw new Error("realtime connection was superseded");
        }
      } catch (error) {
        // Invalidate any still-running preparation from this attempt so it
        // cannot install a socket later, and release the single-flight slot.
        if (generation === this.connectGeneration) this.connectGeneration += 1;
        throw error;
      }
    })();
    this.connection = run;
    const clear = (): void => {
      if (this.connection === run) this.connection = null;
    };
    run.then(clear, clear);
    return run;
  }

  disconnect(): void {
    // Invalidate the single-flight connection promise: a pending connect must
    // not be handed to a post-disconnect caller (it rejects on the socket's
    // disconnected waiter) and a stale preparation must not install a socket.
    this.connectGeneration += 1;
    this.connection = null;
    this.inner?.disconnect();
  }

  /**
   * Recover a suspended tab: if the socket is gone, connect immediately
   * (bypassing the exponential reconnect backoff); with force=true, replace a
   * possibly half-open socket so every controller resubscribes.
   */
  wake(force = false): void {
    if (this.socket !== null) {
      this.socket.wake(force);
      return;
    }
    if (this.injectedTransport !== undefined) return;
    if (!this.isOpen()) void this.connect().catch(() => undefined);
  }

  isOpen(): boolean {
    return this.inner !== null && this.inner.isOpen();
  }

  subscribe(sessionId: string, afterSeq: bigint): void {
    this.requireInner().subscribe(sessionId, afterSeq);
  }

  unsubscribe(sessionId: string): void {
    this.requireInner().unsubscribe(sessionId);
  }

  fetch(sessionId: string, beforeSeq: bigint, limit: number, cursor?: string): void {
    this.requireInner().fetch(sessionId, beforeSeq, limit, cursor);
  }

  ack(sessionId: string, seq: bigint): void {
    this.requireInner().ack(sessionId, seq);
  }

  sendCommand(command: CommandFrame): void {
    this.requireInner().sendCommand(command);
  }

  onEvents(handler: V2FrameHandler): () => void {
    this.frameHandlers.add(handler);
    return () => {
      this.frameHandlers.delete(handler);
    };
  }

  onState(handler: V2StateHandler): () => void {
    this.stateHandlers.add(handler);
    handler(this.state, this.stateDetail);
    return () => {
      this.stateHandlers.delete(handler);
    };
  }

  /**
   * Publish a connection state observed above the transport (for example a
   * terminal protocol mismatch detected from an ErrorFrame, or an auth
   * rejection on an injected test transport). Real socket changes already
   * flow through the normal bridge.
   */
  reportState(state: V2ConnectionState, detail?: string): void {
    if (this.state === state && this.stateDetail === detail) return;
    this.state = state;
    this.stateDetail = detail;
    for (const handler of [...this.stateHandlers]) handler(state, detail);
  }

  /* -------------------------------- accessors ----------------------------- */

  connectionState(): V2ConnectionState {
    return this.state;
  }

  helloFrame(): ReturnType<WaystationV2Socket["helloFrame"]> {
    return this.socket?.helloFrame() ?? null;
  }

  /* -------------------------------- internals ----------------------------- */

  private async createSocket(generation: number): Promise<V2Transport> {
    const timeoutMs = this.options.connectPrepareTimeoutMs ?? V2_CONNECT_PREPARE_TIMEOUT_MS;
    return runWithConnectTimeout(async () => {
      const beforeConnect = this.options.beforeConnect;
      if (beforeConnect !== undefined) await beforeConnect();
      if (generation !== this.connectGeneration) throw new Error("realtime connection was superseded");
      const deviceId = (this.options.deviceId ?? "").trim() || (await this.deviceIdProvider());
      if (generation !== this.connectGeneration) throw new Error("realtime connection was superseded");
      return new WaystationV2Socket({
        url: this.options.url ?? DEFAULT_V2_REALTIME_URL,
        deviceId,
        ticket: this.options.ticket ?? "",
        ...(this.options.hostId !== undefined && this.options.hostId !== ""
          ? { hostId: this.options.hostId }
          : {}),
        ...(this.options.pingIntervalMs !== undefined ? { pingIntervalMs: this.options.pingIntervalMs } : {}),
        ...(this.options.reconnectMinMs !== undefined ? { reconnectMinMs: this.options.reconnectMinMs } : {}),
        ...(this.options.reconnectMaxMs !== undefined ? { reconnectMaxMs: this.options.reconnectMaxMs } : {}),
        // Frames are fanned out through `onEvents` below; there is no second
        // consumer, so the required constructor callback is a no-op.
        onFrame: () => undefined,
        ...(this.options.WebSocketImpl !== undefined ? { WebSocketImpl: this.options.WebSocketImpl } : {}),
      });
    }, timeoutMs, "realtime connect preparation");
  }

  private bridge(inner: V2Transport): void {
    if (this.bridged) return;
    this.bridged = true;
    inner.onEvents((frame) => {
      for (const handler of [...this.frameHandlers]) handler(frame);
    });
    inner.onState?.((state, detail) => {
      this.state = state;
      this.stateDetail = detail;
      for (const handler of [...this.stateHandlers]) handler(state, detail);
    });
  }

  private requireInner(): V2Transport {
    if (this.inner === null || !this.inner.isOpen()) throw new AwV2OfflineError();
    return this.inner;
  }
}

/* -------------------------------------------------------------------------- */
/* Session-scoped transport                                                   */
/* -------------------------------------------------------------------------- */

/**
 * Per-session facade over the shared connection. Client-core filters most
 * session-scoped frames itself; this facade additionally prevents one open
 * controller from observing another session's snapshot/events/fetch/resync.
 */
export class SessionScopedTransport implements V2Transport {
  private readonly frameHandlers = new Set<V2FrameHandler>();
  private readonly stateHandlers = new Set<V2StateHandler>();
  private readonly unsubscribers: Array<() => void> = [];

  constructor(
    private readonly shared: SharedV2Transport,
    readonly sessionId: string,
  ) {
    this.unsubscribers.push(
      shared.onEvents((frame) => {
        if (!this.accepts(frame)) return;
        for (const handler of [...this.frameHandlers]) handler(frame);
      }),
    );
    this.unsubscribers.push(
      shared.onState((state, detail) => {
        for (const handler of [...this.stateHandlers]) handler(state, detail);
      }),
    );
  }

  connect(): Promise<void> {
    return this.shared.connect();
  }

  disconnect(): void {
    // The shared connection outlives one session; closing it here would break
    // every other open conversation. The registry's dispose path handles it.
  }

  isOpen(): boolean {
    return this.shared.isOpen();
  }

  subscribe(sessionId: string, afterSeq: bigint): void {
    this.shared.subscribe(sessionId, afterSeq);
  }

  unsubscribe(sessionId: string): void {
    this.shared.unsubscribe(sessionId);
  }

  fetch(sessionId: string, beforeSeq: bigint, limit: number, cursor?: string): void {
    this.shared.fetch(sessionId, beforeSeq, limit, cursor);
  }

  ack(sessionId: string, seq: bigint): void {
    this.shared.ack(sessionId, seq);
  }

  sendCommand(command: CommandFrame): void {
    this.shared.sendCommand(command);
  }

  onEvents(handler: V2FrameHandler): () => void {
    this.frameHandlers.add(handler);
    return () => {
      this.frameHandlers.delete(handler);
    };
  }

  onState(handler: V2StateHandler): () => void {
    this.stateHandlers.add(handler);
    handler(this.shared.connectionState());
    return () => {
      this.stateHandlers.delete(handler);
    };
  }

  dispose(): void {
    for (const unsubscribe of this.unsubscribers.splice(0, this.unsubscribers.length)) unsubscribe();
    this.frameHandlers.clear();
    this.stateHandlers.clear();
  }

  /**
   * Session attribution for one ServerFrame. `command_result` and `error`
   * frames have no session id in WTP v2, so they are delivered to all scoped
   * controllers (command results match by `command_id`; errors are
   * connection-scoped protocol failures).
   */
  private accepts(frame: ServerFrame): boolean {
    switch (frame.body.case) {
      case "snapshot":
      case "events":
      case "fetchResult":
      case "transientDelta":
        return frame.body.value.sessionId === this.sessionId;
      case "resync":
        return frame.body.value.sessionId === "" || frame.body.value.sessionId === this.sessionId;
      case "runtime":
        return frame.body.value.sessionId === "" || frame.body.value.sessionId === this.sessionId;
      case "queue":
        // Live mailbox snapshots are session-scoped. The durable queue_state
        // event remains the source of truth, but applying the frame keeps the
        // composer's queue dock instant after a reconnect.
        {
          const queueSession = frame.body.value.queue?.sessionId ?? "";
          return queueSession === "" || queueSession === this.sessionId;
        }
      case "commandResult":
      case "hello":
      case "error":
      case "pong":
        return true;
      default:
        return false;
    }
  }
}

/* -------------------------------------------------------------------------- */
/* Command tracker                                                            */
/* -------------------------------------------------------------------------- */

type WaiterKind = "accept" | "terminal";

interface CommandWaiter {
  readonly kind: WaiterKind;
  readonly resolve: (result: AwV2CommandResult) => void;
  readonly reject: (error: AwV2CommandError) => void;
  timer: ReturnType<typeof setTimeout> | null;
}

/* -------------------------------------------------------------------------- */
/* Client                                                                     */
/* -------------------------------------------------------------------------- */

/**
 * One shared WTP v2 connection plus a per-session `SessionSyncController`
 * registry. REST stays on the injected `AwClient`; only commands that need raw
 * framing (session creation) are built here.
 */
export class AwV2Client {
  readonly transport: SharedV2Transport;
  private readonly client: AwClient;
  private readonly controllerOptions: Omit<SessionSyncOptions, "transport">;
  private readonly acceptTimeoutMs: number;
  private readonly sessions = new Map<string, AwV2SessionEntry>();
  private readonly commandWaiters = new Map<string, Set<CommandWaiter>>();
  private readonly commandResults = new Map<string, AwV2CommandResult>();
  private readonly unsubscribeFrames: () => void;
  private readonly unsubscribeState: () => void;
  private readonly redirectToLoginFn: (() => void) | undefined;
  private readonly onTerminalErrorFn: ((error: AwV2TerminalError) => void) | undefined;
  private terminalErrorValue: AwV2TerminalError | null = null;
  private authRecoveryPromise: Promise<void> | null = null;
  /** One automatic refresh per auth failure cycle; reset by hello or explicit connect. */
  private authRefreshAttempted = false;
  /** Backoff state for reconnecting after a transient auth-verification failure. */
  private transientRecoveryAttempts = 0;
  private transientRecoveryTimer: ReturnType<typeof setTimeout> | null = null;
  /** Outcome of the most recent auth recovery, for concurrent connect(). */
  private lastRecoveryOutcome: "none" | "success" | "transient" | "terminal" = "none";
  /** Backoff state for initial/pre-socket connect failures. */
  private connectRetryAttempts = 0;
  private connectRetryTimer: ReturnType<typeof setTimeout> | null = null;
  private transportStateValue: V2ConnectionState = "offline";
  private transportStateDetail: string | undefined;
  private disposed = false;
  private idCounter = 0;

  constructor(client: AwClient, options: AwV2ClientOptions = {}) {
    this.client = client;
    const deviceIdProvider =
      options.deviceIdProvider ??
      (async (): Promise<string> => {
        let accountId = "";
        try {
          accountId = (await client.me()).id;
        } catch {
          accountId = "";
        }
        return resolveV2DeviceId(accountId);
      });
    const sharedOptions: SharedTransportOptions & { deviceIdProvider: () => Promise<string> } = {
      deviceIdProvider,
      ...(options.url !== undefined ? { url: options.url } : {}),
      ...(options.beforeConnect !== undefined ? { beforeConnect: options.beforeConnect } : {}),
      ...(options.connectPrepareTimeoutMs !== undefined
        ? { connectPrepareTimeoutMs: options.connectPrepareTimeoutMs }
        : {}),
      ...(options.ticket !== undefined ? { ticket: options.ticket } : {}),
      ...(options.hostId !== undefined ? { hostId: options.hostId } : {}),
      ...(options.deviceId !== undefined ? { deviceId: options.deviceId } : {}),
      ...(options.WebSocketImpl !== undefined ? { WebSocketImpl: options.WebSocketImpl } : {}),
      ...(options.pingIntervalMs !== undefined ? { pingIntervalMs: options.pingIntervalMs } : {}),
      ...(options.reconnectMinMs !== undefined ? { reconnectMinMs: options.reconnectMinMs } : {}),
      ...(options.reconnectMaxMs !== undefined ? { reconnectMaxMs: options.reconnectMaxMs } : {}),
    };
    this.transport =
      options.transport !== undefined
        ? SharedV2Transport.overTransport(options.transport, sharedOptions)
        : new SharedV2Transport(sharedOptions);
    const controllerOptions = options.controller ?? {};
    this.controllerOptions = {
      ...controllerOptions,
      timeouts: {
        commandMs: DEFAULT_COMMAND_TIMEOUT_MS,
        ...(controllerOptions.timeouts ?? {}),
      },
    };
    this.acceptTimeoutMs = options.acceptTimeoutMs ?? DEFAULT_ACCEPT_TIMEOUT_MS;
    this.redirectToLoginFn = options.redirectToLogin;
    this.onTerminalErrorFn = options.onTerminalError;
    this.unsubscribeFrames = this.transport.onEvents((frame) => this.handleFrame(frame));
    this.unsubscribeState = this.transport.onState((state, detail) => this.handleTransportState(state, detail));
  }

  /* ------------------------------- connection ---------------------------- */

  /**
   * Establish the shared connection (idempotent, single-flight).
   *
   * `retryNow` marks an explicit user retry: only then may a `connect()` that
   * joined an auth recovery end in the transient-backoff state preempt the
   * scheduled reconnect.
   */
  async connect(options: { retryNow?: boolean } = {}): Promise<void> {
    // Serialize with an in-flight auth recovery: that recovery may be about to
    // replace the socket or declare the session terminal. Letting a concurrent
    // `connect()` (for example from `createSession()`) race its
    // disconnect/reconnect is what could leave the transport offline with
    // `closedByUser` set.
    let joinedRecovery = false;
    while (this.authRecoveryPromise !== null) {
      if (this.disposed) throw new Error("v2 client disposed");
      joinedRecovery = true;
      const recovery = this.authRecoveryPromise;
      try {
        await recovery;
      } catch {
        // Recovery converts its own failures into terminal/transient state.
      }
    }
    if (this.disposed) throw new Error("v2 client disposed");
    if (joinedRecovery && this.terminalErrorValue !== null) {
      const error = new Error(this.terminalErrorValue.message || "authentication required") as Error & { code?: string };
      error.code = this.terminalErrorValue.code;
      throw error;
    }
    if (joinedRecovery && this.lastRecoveryOutcome === "transient" && options.retryNow !== true) {
      // The recovery ended transiently and armed its own backoff timer. Do not
      // clear/reset it or bypass the scheduled reconnect; only an explicit
      // retry may preempt the backoff.
      const error = new Error("realtime reconnection is backing off") as Error & {
        code?: string;
        retryable?: boolean;
      };
      error.code = "reconnect_pending";
      error.retryable = true;
      throw error;
    }
    this.clearConnectRetry();
    this.connectRetryAttempts = 0;
    try {
      await this.performConnect();
    } catch (error) {
      if (this.canScheduleConnectRetry()) this.scheduleConnectRetry();
      throw error;
    }
  }

  /** One transport open attempt, called by connect() and the retry timer. */
  private async performConnect(): Promise<void> {
    // An explicit connect/retry clears a terminal auth/protocol state so a
    // subsequent success can restore the connection.
    const hadTerminal = this.terminalErrorValue !== null;
    this.terminalErrorValue = null;
    this.authRefreshAttempted = false;
    this.lastRecoveryOutcome = "none";
    this.clearTransientRecovery();
    this.transientRecoveryAttempts = 0;
    // Drop the old socket/connection state before retrying after a terminal
    // rejection (the transport may still report `open` until closed).
    if (hadTerminal) this.transport.disconnect();
    await this.transport.connect();
  }

  private canScheduleConnectRetry(): boolean {
    return (
      !this.disposed &&
      this.terminalErrorValue === null &&
      this.authRecoveryPromise === null &&
      this.transientRecoveryTimer === null &&
      this.lastRecoveryOutcome !== "transient"
    );
  }

  /** Retry a failed initial/pre-socket connect with capped exponential backoff. */
  private scheduleConnectRetry(): void {
    if (!this.canScheduleConnectRetry() || this.connectRetryTimer !== null) return;
    const attempt = this.connectRetryAttempts;
    this.connectRetryAttempts += 1;
    const delayMs = Math.min(1_000 * 2 ** Math.min(attempt, 5), 30_000);
    this.connectRetryTimer = setTimeout(() => {
      this.connectRetryTimer = null;
      if (!this.canScheduleConnectRetry()) return;
      void this.performConnect().then(
        () => {
          this.connectRetryAttempts = 0;
        },
        () => {
          if (this.canScheduleConnectRetry()) this.scheduleConnectRetry();
        },
      );
    }, delayMs);
  }

  private clearConnectRetry(): void {
    if (this.connectRetryTimer !== null) {
      clearTimeout(this.connectRetryTimer);
      this.connectRetryTimer = null;
    }
  }

  isOnline(): boolean {
    return this.transport.isOpen();
  }

  connectionState(): V2ConnectionState {
    return this.transport.connectionState();
  }

  onState(handler: V2StateHandler): () => void {
    return this.transport.onState(handler);
  }

  helloFrame(): ReturnType<SharedV2Transport["helloFrame"]> {
    return this.transport.helloFrame();
  }

  /** Terminal auth/protocol rejection, or null while retrying/online. */
  terminalError(): AwV2TerminalError | null {
    return this.terminalErrorValue;
  }

  /* ------------------------------ registry ------------------------------- */

  /** Register (or return) the controller for one session. Does not subscribe. */
  ensureSession(sessionId: string): AwV2SessionEntry {
    const existing = this.sessions.get(sessionId);
    if (existing !== undefined) return existing;
    const scoped = new SessionScopedTransport(this.transport, sessionId);
    const controller = new SessionSyncController({ ...this.controllerOptions, transport: scoped });
    const entry: AwV2SessionEntry = {
      sessionId,
      controller,
      dispose: () => {
        controller.dispose();
        scoped.dispose();
        if (this.sessions.get(sessionId) === entry) this.sessions.delete(sessionId);
      },
    };
    this.sessions.set(sessionId, entry);
    return entry;
  }

  /** The live controller for a session, if one is registered. */
  session(sessionId: string): AwV2SessionEntry | undefined {
    return this.sessions.get(sessionId);
  }

  /** Create the controller when needed and open the session window. */
  async openSession(sessionId: string, options: AwV2OpenSessionOptions = {}): Promise<AwV2SessionEntry> {
    const entry = this.ensureSession(sessionId);
    if (entry.controller.phase !== "open") await entry.controller.openSession(sessionId, options);
    return entry;
  }

  /**
   * Release one session: unsubscribe, stop timers and drop the controller.
   * The shared socket stays open for the other conversations.
   */
  closeSession(sessionId: string): void {
    const entry = this.sessions.get(sessionId);
    if (entry !== undefined) entry.dispose();
  }

  /** Tear down every controller and the shared socket (logout/teardown). */
  /** Wake the shared transport after the page/app became visible again. */
  wake(force = false): void {
    if (this.terminalErrorValue !== null) return;
    // A pending transient-recovery timer owns the reconnect (the socket is in
    // its terminal state until that reconnect replaces it); keep it alive.
    this.transport.wake(force);
  }

  dispose(): void {
    if (this.disposed) return;
    this.disposed = true;
    this.clearTransientRecovery();
    this.clearConnectRetry();
    for (const entry of [...this.sessions.values()]) entry.dispose();
    this.sessions.clear();
    this.rejectAllWaiters("v2 client disposed");
    this.unsubscribeFrames();
    this.unsubscribeState();
    this.transport.disconnect();
  }

  /* ------------------------------- commands ------------------------------ */

  /**
   * Resolve when a command is admitted (accepted/running) or already terminal.
   * Rejects on failed/expired or when the acceptance deadline passes.
   */
  observeCommand(
    commandId: string,
    options: { timeoutMs?: number } = {},
  ): Promise<AwV2CommandResult> {
    const cached = this.commandResults.get(commandId);
    if (cached !== undefined && COMMAND_ACCEPT_STATES.has(cached.state)) {
      if (COMMAND_FAILURE_STATES.has(cached.state)) return Promise.reject(commandErrorFrom(cached));
      return Promise.resolve(cached);
    }
    const timeoutMs = options.timeoutMs ?? this.acceptTimeoutMs;
    return new Promise<AwV2CommandResult>((resolve, reject) => {
      const waiter: CommandWaiter = {
        kind: "accept",
        resolve,
        reject,
        timer: timer(() => {
          this.removeWaiter(commandId, waiter);
          reject(
            new AwV2CommandError(`command ${commandId} was not accepted in ${timeoutMs}ms`, {
              commandId,
              state: "timeout",
              code: "command_accept_timeout",
            }),
          );
        }, timeoutMs),
      };
      this.addWaiter(commandId, waiter);
    });
  }

  /**
   * Resolve on the durable terminal success of a command (`succeeded` /
   * `result_unknown`); reject on terminal failure. Callers that already
   * observed acceptance use this for the long tail, so the default timeout is
   * deliberately generous.
   */
  awaitCommandTerminal(
    commandId: string,
    options: { timeoutMs?: number } = {},
  ): Promise<AwV2CommandResult> {
    const cached = this.commandResults.get(commandId);
    if (cached !== undefined && COMMAND_TERMINAL_STATES.has(cached.state)) return Promise.resolve(cached);
    if (cached !== undefined && COMMAND_FAILURE_STATES.has(cached.state)) return Promise.reject(commandErrorFrom(cached));
    const timeoutMs = options.timeoutMs ?? DEFAULT_COMMAND_TIMEOUT_MS;
    return new Promise<AwV2CommandResult>((resolve, reject) => {
      const waiter: CommandWaiter = {
        kind: "terminal",
        resolve,
        reject,
        timer: timer(() => {
          this.removeWaiter(commandId, waiter);
          reject(
            new AwV2CommandError(`command ${commandId} did not reach a terminal state`, {
              commandId,
              state: "timeout",
              code: "command_timeout",
            }),
          );
        }, timeoutMs),
      };
      this.addWaiter(commandId, waiter);
    });
  }

  /**
   * Send `create_session` and resolve once the new WTP session id is known.
   *
   * The Server may report the id in the command result JSON, in the terminal
   * result, or only through the session list after its post-command scan. All
   * three are checked; the list fallback matches a row that was not known
   * before the command (cwd + initial-text prefix, then "the only new row").
   */
  async createSession(input: AwV2CreateSessionInput): Promise<AwV2CreatedSession> {
    // Creating a session is a user-initiated action: it may preempt an armed
    // transient auth backoff instead of failing with reconnect_pending.
    await this.connect({ retryNow: true });
    const knownIds = new Set<string>(input.knownSessionIds ?? []);
    for (const row of await this.refreshRows()) knownIds.add(row.id);

    const target = await resolveCreateTarget(this.client, input);
    const commandId = input.commandId ?? this.newCommandId();
    const clientMessageId = input.clientMessageId ?? this.newClientMessageId();
    const frame = create(CommandFrameSchema, {
      commandId,
      hostId: target.hostId,
      harnessId: target.harnessId,
      clientMessageId,
      command: {
        case: "createSession",
        value: create(CreateSessionSchema, {
          cwd: input.cwd ?? "",
          initialText: input.initialText,
          model: input.model ?? "",
          reasoningEffort: input.reasoningEffort ?? "",
          permissionMode: input.permissionMode ?? "",
          attachmentIds: input.attachmentIds ?? [],
        }),
      },
    });

    const acceptedPromise = this.observeCommand(commandId, {
      timeoutMs: input.acceptTimeoutMs ?? DEFAULT_ACCEPT_TIMEOUT_MS,
    });
    acceptedPromise.catch(() => undefined);
    this.transport.sendCommand(frame);
    const accepted = await acceptedPromise;

    let sessionId = sessionIdFromResultJson(accepted.resultJson);
    if (sessionId !== "") return { sessionId, commandId };

    const resolveTimeoutMs = input.resolveTimeoutMs ?? DEFAULT_CREATE_RESOLVE_TIMEOUT_MS;
    const pollIntervalMs = Math.max(50, input.pollIntervalMs ?? DEFAULT_CREATE_POLL_MS);
    const terminalPromise = this.awaitCommandTerminal(commandId, { timeoutMs: resolveTimeoutMs });
    terminalPromise.catch(() => undefined);
    const deadline = Date.now() + resolveTimeoutMs;
    const prefix = input.initialText.slice(0, 32);
    const cwd = input.cwd ?? "";

    while (sessionId === "" && Date.now() < deadline) {
      const winner = await Promise.race([
        terminalPromise.then(
          (result) => ({ kind: "terminal" as const, result }),
          (error: unknown) => ({ kind: "error" as const, error }),
        ),
        sleep(pollIntervalMs).then(() => ({ kind: "tick" as const })),
      ]);
      if (winner.kind === "error") {
        throw winner.error instanceof AwV2CommandError
          ? winner.error
          : new AwV2CommandError(String(winner.error), { commandId, state: "failed", code: "command_failed" });
      }
      if (winner.kind === "terminal") {
        sessionId = sessionIdFromResultJson(winner.result.resultJson);
        if (sessionId !== "") break;
      }
      const rows = await this.refreshRows();
      const candidates = rows.filter((row) => !knownIds.has(row.id) && row.archived !== true);
      const matched = candidates.find(
        (row) => samePath(row.cwd, cwd) && (prefix === "" || row.title.includes(prefix)),
      );
      const chosen = matched ?? (candidates.length === 1 ? candidates[0] : undefined);
      if (chosen !== undefined) sessionId = chosen.id;
    }
    if (sessionId === "") {
      throw new AwV2CommandError(
        t("会话已创建但服务端未返回 session id", "The session was created but the server did not return a session id."),
        {
        commandId,
        state: accepted.state,
        code: "invalid_response",
        },
      );
    }
    return { sessionId, commandId };
  }

  /**
   * Check one existing session's access state, or confirm a stop/takeover of
   * the owner represented by `takeoverToken` for any harness.
   *
   * This goes through the shared realtime connection rather than a session
   * controller: a status check must not subscribe to the session timeline or
   * depend on the conversation being open. The Server answers with a durable
   * `command_result`; only a successful terminal result whose JSON says
   * `available` (or a verified local stop with `released: true`) means the
   * action took effect.
   */
  async sessionAccess(
    sessionId: string,
    options: AwV2SessionAccessOptions = {},
  ): Promise<AwV2SessionAccess> {
    const target = sessionId.trim();
    if (target === "") {
      throw new AwV2CommandError(t("会话不存在。", "The session does not exist."), {
        commandId: "",
        state: "failed",
        code: "session_not_found",
      });
    }
    // An explicit user action may preempt an armed transient auth backoff.
    await this.connect({ retryNow: true });
    const commandId = this.newCommandId();
    const frame = create(CommandFrameSchema, {
      commandId,
      sessionId: target,
      command: {
        case: "sessionAccess",
        value: create(SessionAccessSchema, { takeoverToken: options.takeoverToken ?? "" }),
      },
    });
    const timeoutMs = options.timeoutMs ?? SESSION_ACCESS_TIMEOUT_MS;
    const terminal = this.awaitCommandTerminal(commandId, { timeoutMs });
    terminal.catch(() => undefined);
    this.transport.sendCommand(frame);
    const result = await terminal;
    return parseSessionAccessResult(result.resultJson);
  }

  private newCommandId(): string {
    const randomUUID = globalThis.crypto?.randomUUID;
    if (typeof randomUUID === "function") return `cmd_${randomUUID.call(globalThis.crypto)}`;
    this.idCounter += 1;
    return `cmd_${Date.now()}_${this.idCounter}`;
  }

  private newClientMessageId(): string {
    const randomUUID = globalThis.crypto?.randomUUID;
    if (typeof randomUUID === "function") return `msg_${randomUUID.call(globalThis.crypto)}`;
    this.idCounter += 1;
    return `msg_${Date.now()}_${this.idCounter}`;
  }

  /* -------------------------------- frames ------------------------------- */

  private handleFrame(frame: ServerFrame): void {
    if (frame.body.case === "hello") {
      // The v2 hello is the only negotiated capability source now that the v1
      // socket is deleted; the REST adapter reads this for queue.v2 etc.
      this.client.setServerCapabilities?.(frame.body.value.capabilities);
      // A negotiated hello proves the connection authenticated successfully;
      // a later rejection starts a fresh single-refresh cycle.
      this.authRefreshAttempted = false;
      this.transientRecoveryAttempts = 0;
      this.clearTransientRecovery();
      this.connectRetryAttempts = 0;
      this.clearConnectRetry();
      return;
    }
    if (frame.body.case === "error") {
      this.handleServerError(frame.body.value);
      return;
    }
    if (frame.body.case !== "commandResult") return;
    const result = normalizeCommandResult(frame.body.value);
    if (result.commandId === "") return;
    this.rememberCommandResult(result);
    const waiters = this.commandWaiters.get(result.commandId);
    if (waiters === undefined) return;
    for (const waiter of [...waiters]) {
      if (waiter.kind === "accept") {
        if (COMMAND_FAILURE_STATES.has(result.state)) {
          this.settleWaiter(result.commandId, waiter, result, commandErrorFrom(result));
        } else if (COMMAND_ACCEPT_STATES.has(result.state)) {
          this.settleWaiter(result.commandId, waiter, result, null);
        }
        continue;
      }
      if (COMMAND_TERMINAL_STATES.has(result.state)) {
        this.settleWaiter(result.commandId, waiter, result, null);
      } else if (COMMAND_FAILURE_STATES.has(result.state)) {
        this.settleWaiter(result.commandId, waiter, result, commandErrorFrom(result));
      }
    }
  }

  /* --------------------------- fatal auth/protocol ------------------------ */

  private handleServerError(frame: ErrorFrame): void {
    const code = frame.code.trim().toLowerCase();
    if (AUTH_ERROR_CODES.has(code)) {
      this.triggerAuthRecovery();
      return;
    }
    if (code === "protocol_mismatch") {
      this.markTerminal({
        kind: "protocol_mismatch",
        code,
        message:
          frame.message.trim() !== ""
            ? frame.message
            : t("服务端协议版本不匹配，请刷新或升级客户端。", "The server protocol version does not match this client. Refresh or update the app."),
      });
    }
    // Other error frames are request-scoped or retryable; the socket/controller
    // keep their normal retry behavior.
  }

  private handleTransportState(state: V2ConnectionState, detail?: string): void {
    this.transportStateValue = state;
    this.transportStateDetail = detail;
    if (this.disposed) return;
    if (state === "error" && detail === V2_PROTOCOL_MISMATCH_DETAIL) {
      this.markTerminal({
        kind: "protocol_mismatch",
        code: "protocol_mismatch",
        message: t("服务端协议版本不匹配，请刷新或升级客户端。", "The server protocol version does not match this client. Refresh or update the app."),
      });
      return;
    }
    if (state === "error" && detail === V2_UNAUTHORIZED_DETAIL && this.terminalErrorValue === null) {
      this.triggerAuthRecovery();
      return;
    }
    if (state === "online") {
      this.connectRetryAttempts = 0;
      this.clearConnectRetry();
    }
  }

  /**
   * Single-flight auth recovery: refresh/verify through the REST client's
   * 401-refresh path (`ensureAuth` + `me`), then reopen the socket once. A
   * failure (or a second rejection after a successful refresh) is terminal:
   * emit the unauthorized state and navigate to login.
   */
  private triggerAuthRecovery(): void {
    if (this.disposed || this.authRecoveryPromise !== null || this.terminalErrorValue !== null) return;
    if (this.authRefreshAttempted) {
      this.lastRecoveryOutcome = "terminal";
      this.failAuth({
        kind: "unauthorized",
        code: "unauthorized",
        message: t("登录状态已失效，请重新登录。", "Your session has expired. Please sign in again."),
      });
      return;
    }
    this.authRefreshAttempted = true;
    this.lastRecoveryOutcome = "none";
    let transientFailure = false;
    const run = (async (): Promise<void> => {
      const verifyController = typeof AbortController === "function" ? new AbortController() : null;
      let verifyTimer: ReturnType<typeof setTimeout> | null = null;
      try {
        const verify = (async (): Promise<void> => {
          const ensureAuth = this.client.ensureAuth;
          if (typeof ensureAuth === "function") await ensureAuth.call(this.client);
          await this.client.me(verifyController !== null ? { signal: verifyController.signal } : undefined);
        })();
        const deadline = new Promise<never>((_resolve, reject) => {
          verifyTimer = setTimeout(() => {
            try {
              verifyController?.abort();
            } catch {
              // Already aborted.
            }
            reject(new Error("authentication verification timed out"));
          }, V2_AUTH_RECOVERY_VERIFY_TIMEOUT_MS);
        });
        await Promise.race([verify, deadline]);
      } catch (error) {
        if (!this.disposed) {
          if (isAuthFailure(error)) {
            this.lastRecoveryOutcome = "terminal";
            this.failAuthFromError(error);
          } else {
            // A network/5xx failure is not an auth verdict. Keep the session
            // state intact and put the socket back into its normal reconnect
            // loop (with backoff) so a later rejection can retry the refresh.
            transientFailure = true;
            this.lastRecoveryOutcome = "transient";
            this.authRefreshAttempted = false;
            this.scheduleTransientReconnect();
          }
        }
        return;
      } finally {
        if (verifyTimer !== null) clearTimeout(verifyTimer);
      }
      if (this.disposed || this.terminalErrorValue !== null) return;
      this.lastRecoveryOutcome = "success";
      this.clearTransientRecovery();
      this.transientRecoveryAttempts = 0;
      try {
        // Drop any half-open/terminal socket before opening a fresh
        // authenticated connection with the refreshed cookie.
        this.transport.disconnect();
        await this.transport.connect();
      } catch {
        if (this.disposed || this.terminalErrorValue !== null) return;
        if (this.transportStateValue === "error" && this.transportStateDetail === V2_UNAUTHORIZED_DETAIL) {
          // afterAuthRecovery decides whether this second rejection is terminal.
          return;
        }
        // Auth verified but the reconnect itself failed (connect timeout or
        // offline preparation). Arm the backoff chain so the socket cannot
        // remain stranded; start at 1s since this attempt just failed.
        this.lastRecoveryOutcome = "transient";
        this.clearConnectRetry();
        if (this.transientRecoveryTimer === null) {
          if (this.transientRecoveryAttempts === 0) this.transientRecoveryAttempts = 1;
          this.scheduleTransientReconnect();
        }
      }
    })();
    this.authRecoveryPromise = run;
    const settle = (): void => {
      if (this.authRecoveryPromise === run) this.authRecoveryPromise = null;
      if (!transientFailure) this.afterAuthRecovery();
    };
    void run.then(settle, settle);
  }

  /**
   * Reopen the transport after a transient auth-verification failure. The
   * first retry is immediate; repeated failures back off up to 30 seconds so a
   * reachable-but-broken server cannot be hammered in a tight loop.
   */
  private scheduleTransientReconnect(): void {
    if (this.disposed || this.terminalErrorValue !== null || this.transientRecoveryTimer !== null) return;
    // A recovery backoff owns reconnection now; an initial-connect retry timer
    // must not compete with it.
    this.clearConnectRetry();
    this.connectRetryAttempts = 0;
    // Drop the socket's terminal error state immediately so the connection
    // badge reports offline (not unauthorized) while backoff waits. The timer
    // below owns the next connect attempt.
    try {
      this.transport.disconnect();
    } catch {
      // Best effort; connect below replaces the socket.
    }
    const attempt = this.transientRecoveryAttempts;
    this.transientRecoveryAttempts += 1;
    const delayMs = attempt === 0 ? 0 : Math.min(1_000 * 2 ** Math.min(attempt - 1, 5), 30_000);
    this.transientRecoveryTimer = setTimeout(() => {
      this.transientRecoveryTimer = null;
      if (this.disposed || this.terminalErrorValue !== null) return;
      const outcomeAtConnect = this.lastRecoveryOutcome;
      void Promise.resolve()
        .then(() => this.transport.connect())
        .then(
          () => undefined,
          () => {
            if (this.disposed || this.terminalErrorValue !== null) return;
            // A new auth recovery, explicit connect or already-armed timer
            // owns the next attempt; only a failed recovery reconnect under
            // the same backoff state should reschedule here.
            if (this.authRecoveryPromise !== null || this.transientRecoveryTimer !== null) return;
            if (this.lastRecoveryOutcome !== outcomeAtConnect) return;
            // The recovery reconnect itself failed (offline/prepare timeout
            // before the socket could schedule its own retry): keep the
            // backoff chain alive with the next attempt.
            this.scheduleTransientReconnect();
          },
        );
    }, delayMs);
  }

  private clearTransientRecovery(): void {
    if (this.transientRecoveryTimer !== null) {
      clearTimeout(this.transientRecoveryTimer);
      this.transientRecoveryTimer = null;
    }
  }

  private afterAuthRecovery(): void {
    if (this.disposed || this.terminalErrorValue !== null) return;
    if (this.transportStateValue === "error" && this.transportStateDetail === V2_UNAUTHORIZED_DETAIL) {
      // A rejection landed while the recovery promise was finishing.
      this.triggerAuthRecovery();
    }
  }

  private failAuthFromError(error: unknown): void {
    if (!isAuthFailure(error)) return;
    const code = errorCodeOf(error) || "unauthorized";
    const message =
      error instanceof Error && error.message.trim() !== ""
        ? error.message
        : t("登录状态已失效，请重新登录。", "Your session has expired. Please sign in again.");
    this.failAuth({ kind: "unauthorized", code, message });
  }

  private failAuth(error: AwV2TerminalError): void {
    if (this.terminalErrorValue !== null) return;
    this.markTerminal(error);
    this.redirectToLogin();
  }

  private markTerminal(error: AwV2TerminalError): void {
    if (this.disposed || this.terminalErrorValue !== null) return;
    this.terminalErrorValue = error;
    this.clearTransientRecovery();
    this.clearConnectRetry();
    this.transport.reportState(
      "error",
      error.kind === "unauthorized" ? V2_UNAUTHORIZED_DETAIL : V2_PROTOCOL_MISMATCH_DETAIL,
    );
    try {
      this.onTerminalErrorFn?.(error);
    } catch {
      // Observers must not break connection teardown.
    }
  }

  private redirectToLogin(): void {
    try {
      if (this.redirectToLoginFn !== undefined) {
        this.redirectToLoginFn();
        return;
      }
      defaultRedirectToLogin();
    } catch {
      // A failed navigation must not leave the client in a broken state.
    }
  }

  private rememberCommandResult(result: AwV2CommandResult): void {
    this.commandResults.set(result.commandId, result);
    while (this.commandResults.size > MAX_CACHED_COMMAND_RESULTS) {
      const oldest = this.commandResults.keys().next();
      if (oldest.done === true) break;
      this.commandResults.delete(oldest.value);
    }
  }

  private addWaiter(commandId: string, waiter: CommandWaiter): void {
    let waiters = this.commandWaiters.get(commandId);
    if (waiters === undefined) {
      waiters = new Set();
      this.commandWaiters.set(commandId, waiters);
    }
    waiters.add(waiter);
  }

  private removeWaiter(commandId: string, waiter: CommandWaiter): void {
    const waiters = this.commandWaiters.get(commandId);
    if (waiters === undefined) return;
    waiters.delete(waiter);
    if (waiters.size === 0) this.commandWaiters.delete(commandId);
    if (waiter.timer !== null) {
      clearTimeout(waiter.timer);
      waiter.timer = null;
    }
  }

  private settleWaiter(
    commandId: string,
    waiter: CommandWaiter,
    result: AwV2CommandResult,
    error: AwV2CommandError | null,
  ): void {
    this.removeWaiter(commandId, waiter);
    if (error !== null) waiter.reject(error);
    else waiter.resolve(result);
  }

  private rejectAllWaiters(message: string): void {
    for (const [commandId, waiters] of [...this.commandWaiters]) {
      for (const waiter of [...waiters]) {
        this.settleWaiter(
          commandId,
          waiter,
          { commandId, state: "failed", errorCode: "offline", errorMessage: message, resultJson: "" },
          new AwV2CommandError(message, { commandId, state: "failed", code: "offline" }),
        );
      }
    }
  }

  private async refreshRows(): Promise<AwSessionRow[]> {
    try {
      const refresh = this.client.refreshSessions;
      if (typeof refresh === "function") return await refresh.call(this.client);
      return await this.client.listSessions();
    } catch {
      try {
        return await this.client.listSessions();
      } catch {
        return [];
      }
    }
  }
}

/* -------------------------------------------------------------------------- */
/* Create target selection                                                    */
/* -------------------------------------------------------------------------- */

function harnessSupportsCreate(harness: AwHostHarness): boolean {
  if (harness.enabled === false) return false;
  // Declared capability lists are authoritative; an empty list means the
  // Harness has not reported metadata yet and must not be assumed capable.
  return harness.capabilities.includes("create");
}

/**
 * Pick the Host/Harness pair for `create_session`, mirroring the v1 client:
 * explicit target first, then the selected/first online create-capable pair.
 */
async function resolveCreateTarget(
  client: AwClient,
  input: Pick<AwV2CreateSessionInput, "hostId" | "harnessId">,
): Promise<{ hostId: string; harnessId: string }> {
  if (input.hostId !== undefined && input.hostId !== "" && input.harnessId !== undefined && input.harnessId !== "") {
    return { hostId: input.hostId, harnessId: input.harnessId };
  }
  let hosts: AwHost[] = [];
  try {
    hosts = (await client.hosts?.()) ?? [];
  } catch {
    hosts = [];
  }
  if (input.hostId !== undefined && input.hostId !== "") {
    const host = hosts.find((candidate) => candidate.id === input.hostId);
    const harness =
      input.harnessId !== undefined && input.harnessId !== ""
        ? host?.harnesses.find((candidate) => candidate.id === input.harnessId)
        : host?.harnesses.find(harnessSupportsCreate);
    if (harness !== undefined && host !== undefined) return { hostId: host.id, harnessId: harness.id };
  }
  if (input.harnessId !== undefined && input.harnessId !== "") {
    for (const host of hosts) {
      const harness = host.harnesses.find((candidate) => candidate.id === input.harnessId);
      if (harness !== undefined) return { hostId: host.id, harnessId: harness.id };
    }
  }
  const ordered = [...hosts.filter((host) => host.online), ...hosts.filter((host) => !host.online)];
  for (const host of ordered) {
    for (const harness of host.harnesses) {
      if (harnessSupportsCreate(harness)) return { hostId: host.id, harnessId: harness.id };
    }
  }
  throw new AwV2CommandError(
    t("没有可用的 Host/Harness 支持新建会话", "No Host/Harness is available to create a new session."),
    {
    commandId: "",
    state: "failed",
    code: "unsupported_capability",
    },
  );
}

/* -------------------------------------------------------------------------- */
/* Factory                                                                    */
/* -------------------------------------------------------------------------- */

export function createAwV2Client(client: AwClient, options: AwV2ClientOptions = {}): AwV2Client {
  return new AwV2Client(client, options);
}
