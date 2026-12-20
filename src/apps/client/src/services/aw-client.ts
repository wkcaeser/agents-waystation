// AW REST adapter for the fused DSH Web client.
//
// This module is the ONE HTTP data source for the client: account, hosts, the
// session catalog, the durable Host queue and assets come from the AW Server
// over same-origin cookie-authenticated HTTP.
//
// The realtime conversation channel lives in `aw-v2-client.ts` (WTP v2). The
// v1 timeline/command socket that used to live here is deleted with the v1
// message pipeline; this file deliberately imports no protocol bindings and
// owns no WebSocket.
//
// Invariants implemented here:
// - HTTP 401 is surfaced as `AwAuthError`; the client never invents its own
//   login redirect.
// - `hosts()` and `listSessions()` are single-flight with a short TTL, and a
//   401 rotates the access token once before retrying.
// - The server list answer is the whole truth: rows missing from it are
//   dropped instead of living forever in a grow-only map.
// - Queue mutations carry an explicit `revision`; a stale revision surfaces as
//   `AwRequestError` with `queue_revision_conflict` for a refresh-and-retry.

import { t } from "../i18n";

/** Deadline for the lightweight auth probe/refresh used around socket opens. */
export const AUTH_REQUEST_TIMEOUT_MS = 8_000;
/**
 * Error code for "the session could not be verified because the refresh
 * endpoint failed transiently (network/timeout/5xx/429)". Callers must treat
 * this as retryable, never as a logout.
 */
export const AW_AUTH_UNVERIFIED_CODE = "auth_unverified";
/** Reuse a just-finished refresh outcome so one 401 cycle performs one POST. */
export const REFRESH_OUTCOME_REUSE_MS = 1_000;

type AwRefreshOutcome = "refreshed" | "rejected" | "failed";

function authTimeoutSignal(): { signal: AbortSignal | undefined; clear: () => void } {
  if (typeof AbortController === "undefined") return { signal: undefined, clear: () => {} };
  const controller = new AbortController();
  const timer = setTimeout(() => {
    try {
      controller.abort();
    } catch {
      // Aborting an already-settled request is harmless.
    }
  }, AUTH_REQUEST_TIMEOUT_MS);
  return { signal: controller.signal, clear: () => clearTimeout(timer) };
}

export interface AwSessionRow {
  id: string;
  nativeId?: string;
  title: string;
  cwd: string;
  /**
   * Harness kind ("codex" | "claude" | "dsh" | "acp" | "mock") — the badge in
   * the session list. Harness metadata is never inferred from the kind; the
   * `capabilities` map below is the only authority for what may be offered.
   */
  harness: string;
  /** Owning Host id. Display name is available as `hostName`. */
  host: string;
  running: boolean;
  unread: number;
  updatedAt: number;
  capabilities: Record<string, boolean>;

  /* ---- additive extensions (optional; older clients may ignore them) ---- */
  /** Same value as `host`; present so callers can pass a row straight to `selectHost`. */
  hostId?: string;
  hostName?: string;
  harnessId?: string;
  harnessName?: string;
  latestSeq?: number;
  lastReadSeq?: number;
  archived?: boolean;
  sourceState?: string;
  updatedAtIso?: string;
  /** Server runtime state: running|waiting_approval|waiting_input|idle|error|unknown. */
  runtime?: string;
  runtimeReason?: string;
  model?: string;
  reasoningEffort?: string;
  permissionMode?: string;
  catalogRevision?: string;
  /** Search match excerpt returned by the session search endpoint. */
  snippet?: string;
}

export interface AwSessionSearchOptions {
  /** Maximum rows to return; the service passes its `searchResultLimit`. */
  limit?: number;
  /** Optional pagination cursor; ignored when empty/undefined. */
  cursor?: string;
  signal?: AbortSignal;
}

export interface AwSessionSearchPage {
  rows: AwSessionRow[];
  hasMore: boolean;
  nextCursor?: string;
}

export interface AwNoticeOption {
  id: string;
  label: string;
  kind?: string;
}

export interface AwNoticeResolved {
  optionId: string;
  by?: string;
}

export interface AwNotice {
  noticeId: string;
  sessionId: string;
  revision: number;
  kind: string;
  title: string;
  body?: string;
  options: AwNoticeOption[];
  expiresAt?: number;
  resolved?: AwNoticeResolved;

  /* ---- additive extensions (optional; older clients may ignore them) ---- */
  /** open | resolved | cancelled | expired (raw connector status). */
  status?: string;
  createdAt?: number;
  seq?: number;
}

export interface AwQueueContentBlock {
  type: string;
  text?: string;
  assetId?: string;
  mime?: string;
  name?: string;
}

export interface AwQueueItem {
  id: string;
  sessionId: string;
  position: number;
  placement: string;
  state: string;
  revision: number;
  clientItemId: string;
  content: AwQueueContentBlock[];
  createdAt?: string;
  updatedAt?: string;
  lastError?: { code?: string; message?: string } | null;
}

export interface AwQueueSnapshot {
  sessionId: string;
  revision: number;
  items: AwQueueItem[];
}

export interface AwCatalogOption {
  label: string;
  value: string;
  group?: string;
  description?: string;
  reasoningEfforts?: string[];
  defaultReasoningEffort?: string;
}

export interface AwCatalogField {
  type?: string;
  label?: string;
  placeholder?: string;
  roots?: string[];
  options?: AwCatalogOption[];
}

export interface AwHarnessCatalog {
  revision?: string;
  fields?: Record<string, AwCatalogField>;
  defaults?: Record<string, string>;
  capabilities?: Record<string, boolean>;
}

export interface AwHostHarness {
  id: string;
  kind: string;
  displayName?: string;
  version?: string;
  enabled: boolean;
  capabilities: string[];
  catalog?: AwHarnessCatalog;
}

export interface AwHostMetricsAccelerator {
  vendor: string;
  type?: string;
  index?: number;
  name?: string;
  utilPct?: number;
  memoryUsedBytes?: number;
  memoryTotalBytes?: number;
  memoryPct?: number;
  temperatureC?: number;
  powerW?: number;
  processCount?: number;
}

export interface AwHostMetricsSummary {
  schemaVersion?: number;
  sampledAtUnixMs: number;
  intervalMs?: number;
  system?: {
    hostname?: string;
    os?: string;
    platform?: string;
    kernel?: string;
    arch?: string;
    uptimeSec?: number;
  };
  cpu?: {
    usagePct?: number;
    cores?: number;
    model?: string;
    load1?: number;
    load5?: number;
    load15?: number;
  };
  memory?: {
    totalBytes?: number;
    usedBytes?: number;
    availableBytes?: number;
    usedPct?: number;
    swapTotalBytes?: number;
    swapUsedBytes?: number;
    swapUsedPct?: number;
  };
  disks?: Array<{
    mount: string;
    fstype?: string;
    totalBytes?: number;
    usedBytes?: number;
    usedPct?: number;
  }>;
  network?: {
    rxBps?: number;
    txBps?: number;
    interfaces?: Array<{ name: string; rxBps?: number; txBps?: number }>;
  };
  accelerators?: AwHostMetricsAccelerator[];
  dockerAvailable?: boolean;
  containerCount?: number;
  runningContainers?: number;
}

export interface AwHostProcess {
  pid: number;
  ppid?: number;
  user?: string;
  name?: string;
  cmdline?: string;
  cpuPct?: number;
  memoryRssBytes?: number;
  memoryPct?: number;
  status?: string;
}

export interface AwHostAccelProcess {
  vendor?: string;
  deviceIndex?: number;
  deviceName?: string;
  pid: number;
  name?: string;
  memoryUsedBytes?: number;
  memoryPct?: number;
}

export interface AwHostDockerContainer {
  id: string;
  name?: string;
  image?: string;
  state?: string;
  status?: string;
  ports?: string;
  createdAt?: string;
  cpuPct?: number;
  memoryUsed?: string;
  memoryPct?: number;
  pids?: string;
}

export interface AwHostDockerImage {
  id: string;
  repository?: string;
  tag?: string;
  size?: string;
  createdAt?: string;
}

export interface AwSessionFile {
  path: string;
  name: string;
  turnId?: string;
  turnIndex?: number;
}

export interface AwHostDetails {
  schemaVersion?: number;
  sampledAtUnixMs: number;
  summary: AwHostMetricsSummary;
  processes?: AwHostProcess[];
  accelerators?: AwHostMetricsAccelerator[];
  acceleratorProcesses?: AwHostAccelProcess[];
  docker?: {
    available?: boolean;
    error?: string;
    containers?: AwHostDockerContainer[];
    images?: AwHostDockerImage[];
  };
}

export interface AwHost {
  id: string;
  name: string;
  hostname?: string;
  platform?: string;
  role?: string;
  hostKind?: string;
  online: boolean;
  lastSeen?: string;
  harnesses: AwHostHarness[];
  /** Latest resource snapshot from the Connector (no history). */
  metrics?: AwHostMetricsSummary;
}

export interface AwClient {
  me(options?: { signal?: AbortSignal }): Promise<{ id: string; email?: string; displayName?: string; locale?: string; emailVerified?: boolean }>;
  /** Re-send the one-time email verification link. Absent on older servers. */
  resendEmailVerification?(): Promise<{ expiresIn: number; resendAfterSeconds: number }>;
  setLocale?(locale: "zh" | "en"): Promise<{ locale: "zh" | "en" }>;
  /** Advance this device's read cursor for one session. */
  markRead(id: string, seq: number): Promise<void>;
  hosts(options?: { refresh?: boolean }): Promise<AwHost[]>;
  /** Full resource view fetched on demand from the host's Connector. */
  hostDetails?(hostId: string): Promise<AwHostDetails>;
  /** Files written/edited by this session's tool calls, absolute Host paths. */
  sessionFiles?(sessionId: string): Promise<AwSessionFile[]>;
  /** Mint a one-time pairing code for installing a Connector on a machine. */
  createPairingCode?(): Promise<{ code: string; expiresIn: number }>;
  /** Rename one Host owned by this account. */
  renameHost?(hostId: string, name: string): Promise<void>;
  /** Remove one Host and every session/config row derived from it. The
   * `uninstalled` flag reports whether the online Connector accepted the
   * request to remove itself from the machine. */
  deleteHost?(hostId: string): Promise<{ uninstalled: boolean }>;
  selectHost(hostId: string, harnessId?: string): void;
  /** The Host/Harness pair the composer picker selected for the next create. */
  selectedHost?(): { hostId: string; harnessId?: string } | undefined;
  listSessions(): Promise<AwSessionRow[]>;
  /** Force a fresh catalog read (bypasses the TTL, still single-flight). */
  refreshSessions?(): Promise<AwSessionRow[]>;
  /**
   * REST session search (`GET /api/v1/sessions?query=&limit=`). Returns rows
   * already mapped to the catalog row shape plus the optional next cursor;
   * callers that only need a first page do not auto-follow it.
   */
  searchSessions?(query: string, options?: AwSessionSearchOptions): Promise<AwSessionSearchPage>;
  uploadAsset(file: File): Promise<{ assetId: string; url: string }>;
  /** Read one asset's bytes through the cookie-authenticated asset metadata
   * route, which mints a fresh signed URL (so an expired window URL heals). */
  readAsset?(assetId: string): Promise<{ mime: string; bytes: Uint8Array }>;
  archiveSession(id: string, archived?: boolean): Promise<void>;
  /** Rotate the 30-day refresh token into a fresh access cookie. */
  ensureAuth?(): Promise<void>;
  /** Server-advertised capabilities from the WTP v2 hello frame. */
  supports(capability: string): boolean;
  setServerCapabilities?(capabilities: readonly string[]): void;
  queueList?(sessionId: string): Promise<AwQueueSnapshot>;
  queueAdd?(sessionId: string, input: { clientItemId: string; content: AwQueueContentBlock[]; prepend?: boolean }): Promise<AwQueueItem>;
  queueEdit?(sessionId: string, itemId: string, input: { revision: number; content: AwQueueContentBlock[] }): Promise<AwQueueItem>;
  queueRemove?(sessionId: string, itemId: string, revision: number): Promise<void>;
  queueSteer?(sessionId: string, itemId: string, revision: number): Promise<{ commandId: string; itemId: string }>;
  queueRetry?(sessionId: string, itemId: string, revision: number): Promise<AwQueueItem>;
}
export interface AwClientOptions {
  /** Origin to call. Empty string means same-origin (the normal case). */
  baseUrl?: string;
  fetchImpl?: typeof fetch;
}
export class AwRequestError extends Error {
  readonly code: string;
  readonly status: number;
  readonly retryable: boolean;
  readonly body?: unknown;

  constructor(message: string, code: string, status: number, retryable: boolean, body?: unknown) {
    super(message);
    this.name = "AwRequestError";
    this.code = code;
    this.status = status;
    this.retryable = retryable;
    this.body = body;
  }
}

/** The server answered 401: the caller must send the user to /login. */
export class AwAuthError extends AwRequestError {
  constructor(
    message = t("登录状态已过期，请重新登录。", "Your session has expired. Please sign in again."),
    code = "unauthenticated",
    body?: unknown,
  ) {
    super(message, code, 401, false, body);
    this.name = "AwAuthError";
  }
}

/** The realtime socket is not open, so this action cannot be written right now. */
interface RawRuntimeStatus {
  state?: unknown;
  reason?: unknown;
  updatedAt?: unknown;
  source?: unknown;
}

interface RawSessionView {
  id?: unknown;
  hostId?: unknown;
  harnessId?: unknown;
  harnessKind?: unknown;
  nativeSessionId?: unknown;
  title?: unknown;
  cwd?: unknown;
  latestSeq?: unknown;
  lastReadSeq?: unknown;
  unread?: unknown;
  updatedAt?: unknown;
  materialization?: unknown;
  archived?: unknown;
  sourceState?: unknown;
  model?: unknown;
  reasoningEffort?: unknown;
  permissionMode?: unknown;
  runtime?: RawRuntimeStatus | null;
  snippet?: unknown;
}

interface RawHarnessView {
  id?: unknown;
  kind?: unknown;
  displayName?: unknown;
  version?: unknown;
  enabled?: unknown;
  capabilities?: unknown;
  catalog?: unknown;
}

interface RawHostView {
  id?: unknown;
  name?: unknown;
  hostname?: unknown;
  platform?: unknown;
  role?: unknown;
  hostKind?: unknown;
  online?: unknown;
  lastSeen?: unknown;
  harnesses?: unknown;
  metrics?: unknown;
}

/* ------------------------------------------------------------------ */
/* Small helpers                                                      */
/* ------------------------------------------------------------------ */


const HOSTS_TTL_MS = 5_000;
const SESSIONS_TTL_MS = 1_500;
function parseHostMetrics(value: unknown): AwHostMetricsSummary | undefined {
  const record = asRecord(value);
  if (record === null) return undefined;
  const sampledAt = finiteNumber(record.sampledAtUnixMs);
  if (sampledAt === undefined) return undefined;
  return record as unknown as AwHostMetricsSummary;
}

function finiteNumber(value: unknown): number | undefined {
  if (typeof value !== "number" || !Number.isFinite(value)) return undefined;
  return value;
}

function asRecord(value: unknown): Record<string, unknown> | null {
  if (value === null || typeof value !== "object" || Array.isArray(value)) return null;
  return value as Record<string, unknown>;
}

function asString(value: unknown): string {
  if (typeof value === "string") return value;
  if (typeof value === "number" && Number.isFinite(value)) return String(value);
  return "";
}

function asNumber(value: unknown): number {
  if (typeof value === "bigint") return Number(value);
  if (typeof value === "number" && Number.isFinite(value)) return value;
  if (typeof value === "string" && value.trim() !== "") {
    const parsed = Number(value);
    if (Number.isFinite(parsed)) return parsed;
  }
  return 0;
}

function asTime(value: unknown): number {
  if (typeof value === "number" && Number.isFinite(value)) return value;
  if (typeof value === "string" && value.trim() !== "") {
    const parsed = Date.parse(value);
    if (Number.isFinite(parsed)) return parsed;
  }
  return 0;
}

function parseJson(text: string): unknown {
  try {
    return JSON.parse(text);
  } catch {
    return undefined;
  }
}

function uuid(): string {
  const cryptoRef = globalThis.crypto as Crypto | undefined;
  if (cryptoRef && typeof cryptoRef.randomUUID === "function") return cryptoRef.randomUUID();
  // Deterministic fallback keeps ids unique enough for a single tab.
  return `id_${Date.now().toString(36)}_${Math.random().toString(36).slice(2, 10)}`;
}

function normalizeBaseUrl(value: string | undefined): string {
  const trimmed = (value ?? "").trim();
  if (!trimmed) return "";
  return trimmed.replace(/\/+$/, "");
}

function parseQueueItem(raw: unknown): AwQueueItem {
  const record = asRecord(raw) ?? {};
  const content: AwQueueContentBlock[] = [];
  if (Array.isArray(record.content)) {
    for (const rawBlock of record.content) {
      const block = asRecord(rawBlock);
      if (!block) continue;
      const type = asString(block.type);
      if (!type) continue;
      content.push({
        type,
        ...(asString(block.text) ? { text: asString(block.text) } : {}),
        ...(asString(block.assetId) ? { assetId: asString(block.assetId) } : {}),
        ...(asString(block.mime) ? { mime: asString(block.mime) } : {}),
        ...(asString(block.name) ? { name: asString(block.name) } : {}),
      });
    }
  }
  const lastError = asRecord(record.lastError);
  return {
    id: asString(record.id),
    sessionId: asString(record.sessionId),
    position: asNumber(record.position),
    placement: asString(record.placement) || "next-turn",
    state: asString(record.state) || "queued",
    revision: asNumber(record.revision),
    clientItemId: asString(record.clientItemId),
    content,
    ...(asString(record.createdAt) ? { createdAt: asString(record.createdAt) } : {}),
    ...(asString(record.updatedAt) ? { updatedAt: asString(record.updatedAt) } : {}),
    lastError: lastError
      ? { code: asString(lastError.code), message: asString(lastError.message) }
      : null,
  };
}

function parseQueueSnapshot(raw: unknown): AwQueueSnapshot {
  const record = asRecord(raw) ?? {};
  const items = Array.isArray(record.items) ? record.items.map(parseQueueItem) : [];
  return { sessionId: asString(record.sessionId), revision: asNumber(record.revision), items };
}

function capabilityMap(list: readonly string[]): Record<string, boolean> {
  const result: Record<string, boolean> = {};
  for (const name of list) {
    const trimmed = name.trim();
    if (trimmed) result[trimmed] = true;
  }
  return result;
}

function runtimeRunning(state: string): boolean {
  // Approval/input waits keep the turn active; the composer must offer Stop.
  return ["running", "working", "active", "busy", "streaming", "in_progress", "pending", "waiting_approval", "waiting_input"].includes(state);
}

/* ------------------------------------------------------------------ */
/* Client implementation                                              */
/* ------------------------------------------------------------------ */

class AwClientImpl implements AwClient {
  private readonly baseUrl: string;
  private readonly fetchImpl: typeof fetch;

  private readonly rows = new Map<string, AwSessionRow>();
  private hostsCache: AwHost[] = [];
  private hostsLoadedAt = 0;
  private hostsPromise: Promise<AwHost[]> | null = null;
  private serverCapabilities = new Set<string>();
  private createTarget: { hostId: string; harnessId?: string } | null = null;
  private listPromise: { promise: Promise<AwSessionRow[]>; version: number } | null = null;
  private listVersion = 0;
  private listLoadedAt = 0;
  private listCacheRows: AwSessionRow[] = [];
  private deviceIdCache: string | null = null;
  private currentUserId: string | null = null;
  private refreshPromise: Promise<AwRefreshOutcome> | null = null;
  private lastRefreshOutcome: { outcome: AwRefreshOutcome; at: number } | null = null;
  private lastAuthRefreshAt = 0;

  constructor(opts: AwClientOptions = {}) {
    this.baseUrl = normalizeBaseUrl(opts.baseUrl);
    const injected = opts.fetchImpl;
    this.fetchImpl = injected ?? ((input: RequestInfo | URL, init?: RequestInit) => globalThis.fetch(input, init));
  }

  /** Record the capabilities advertised by the v2 hello frame. */
  setServerCapabilities(capabilities: readonly string[]): void {
    this.serverCapabilities = new Set(capabilities);
  }
  /* ---------------- identity & device ---------------- */

  async me(options: { signal?: AbortSignal } = {}): Promise<{ id: string; email?: string; displayName?: string; locale?: string; emailVerified?: boolean }> {
    const body = await this.http<{ user?: { id?: unknown; email?: unknown; displayName?: unknown; locale?: unknown; emailVerified?: unknown } }>(
      "/api/v1/auth/me",
      options.signal !== undefined ? { signal: options.signal } : {},
    );
    const user = asRecord(body.user) ?? {};
    const id = asString(user.id);
    if (!id) throw new AwRequestError(t("账户信息无效。", "Invalid account response."), "invalid_response", 200, false, body);
    if (this.currentUserId !== id) {
      this.currentUserId = id;
      this.deviceIdCache = null;
    }
    return {
      id,
      ...(asString(user.email) ? { email: asString(user.email) } : {}),
      ...(asString(user.displayName) ? { displayName: asString(user.displayName) } : {}),
      ...(asString(user.locale) ? { locale: asString(user.locale) } : {}),
      ...(typeof user.emailVerified === "boolean" ? { emailVerified: user.emailVerified } : {}),
    };
  }

  async resendEmailVerification(): Promise<{ expiresIn: number; resendAfterSeconds: number }> {
    const body = await this.http<{ expiresIn?: unknown; resendAfterSeconds?: unknown }>("/api/v1/auth/email/resend", {
      method: "POST",
    });
    return { expiresIn: asNumber(body.expiresIn), resendAfterSeconds: asNumber(body.resendAfterSeconds) };
  }

  async setLocale(locale: "zh" | "en"): Promise<{ locale: "zh" | "en" }> {
    const body = await this.http<{ user?: { locale?: unknown } }>("/api/v1/auth/me", {
      method: "PATCH",
      body: JSON.stringify({ locale }),
    });
    const saved = asString(asRecord(body.user)?.locale);
    if (saved !== "zh" && saved !== "en") {
      throw new AwRequestError(t("语言偏好保存失败。", "Failed to save the language preference."), "invalid_response", 200, false, body);
    }
    return { locale: saved };
  }

  async markRead(id: string, seq: number): Promise<void> {
    if (!Number.isFinite(seq) || seq < 0) return;
    await this.http(`/api/v1/sessions/${encodeURIComponent(id)}/read`, {
      method: "POST",
      body: JSON.stringify({ seq: Math.trunc(seq) }),
    });
  }

  private deviceId(): string {
    if (this.deviceIdCache) return this.deviceIdCache;
    // Device ids are account-scoped. Reusing the legacy global key after a
    // logout/login can collide with a device owned by the previous account;
    // the Server then refuses the viewer as "unknown viewer device".
    const key = this.currentUserId === null
      ? "waystation.deviceId"
      : `waystation.deviceId:${this.currentUserId}`;
    let stored = "";
    try {
      stored = globalThis.localStorage?.getItem(key) ?? "";
    } catch {
      stored = "";
    }
    const id = stored.trim() || uuid();
    this.deviceIdCache = id;
    try {
      globalThis.localStorage?.setItem(key, id);
    } catch {
      // Private-mode storage failures are harmless: the Server re-provisions
      // unknown viewer devices on connect.
    }
    return id;
  }

  /* ---------------- hosts & sessions ---------------- */

  async createPairingCode(): Promise<{ code: string; expiresIn: number }> {
    const body = await this.http<{ code?: unknown; expiresIn?: unknown }>("/api/v1/devices/pairing-code", { method: "POST" });
    const code = asString(body.code);
    if (code === "") throw new Error("pairing code response did not include a code");
    const expiresIn = typeof body.expiresIn === "number" ? body.expiresIn : 600;
    return { code, expiresIn };
  }

  async renameHost(hostId: string, name: string): Promise<void> {
    await this.http(`/api/v1/hosts/${encodeURIComponent(hostId)}`, {
      method: "PATCH",
      body: JSON.stringify({ name }),
    });
    this.hostsLoadedAt = 0;
    this.hostsCache = this.hostsCache.filter((host) => host.id !== hostId);
  }

  async deleteHost(hostId: string): Promise<{ uninstalled: boolean }> {
    const body = await this.http<{ uninstalled?: unknown }>(`/api/v1/hosts/${encodeURIComponent(hostId)}`, { method: "DELETE" });
    this.hostsLoadedAt = 0;
    this.hostsCache = this.hostsCache.filter((host) => host.id !== hostId);
    return { uninstalled: body.uninstalled === true };
  }

  async hosts(options?: { refresh?: boolean }): Promise<AwHost[]> {
    // Single-flight + short TTL: the Hosts panel and every list refresh ask for
    // this, and a naive per-call fetch produced the /hosts request storm.
    // In-flight callers share one promise; recent callers reuse the cache until
    // it goes stale.
    if (this.hostsPromise !== null) return this.hostsPromise;
    if (!options?.refresh && this.hostsLoadedAt > 0 && Date.now() - this.hostsLoadedAt < HOSTS_TTL_MS) {
      return this.hostsCache;
    }
    return this.fetchHosts();
  }

  private fetchHosts(): Promise<AwHost[]> {
    const pending = (async (): Promise<AwHost[]> => {
      const body = await this.http<{ hosts?: unknown }>("/api/v1/hosts");
      const list = Array.isArray(body.hosts) ? body.hosts : [];
      const hosts: AwHost[] = [];
      for (const raw of list) {
        const record = asRecord(raw) as RawHostView | null;
        if (!record) continue;
        const id = asString(record.id);
        if (!id) continue;
        const harnesses: AwHostHarness[] = [];
        const rawHarnesses = Array.isArray(record.harnesses) ? record.harnesses : [];
        for (const rawHarness of rawHarnesses) {
          const harness = asRecord(rawHarness) as RawHarnessView | null;
          if (!harness) continue;
          const harnessId = asString(harness.id);
          if (!harnessId) continue;
          harnesses.push({
            id: harnessId,
            kind: asString(harness.kind) || asString(harness.id),
            ...(asString(harness.displayName) ? { displayName: asString(harness.displayName) } : {}),
            ...(asString(harness.version) ? { version: asString(harness.version) } : {}),
            enabled: harness.enabled !== false,
            capabilities: Array.isArray(harness.capabilities) ? harness.capabilities.map((value) => asString(value)).filter(Boolean) : [],
            ...(asRecord(harness.catalog) ? { catalog: asRecord(harness.catalog) as AwHarnessCatalog } : {}),
          });
        }
        const hostMetrics = parseHostMetrics(record.metrics);
        hosts.push({
          id,
          name: asString(record.name) || id,
          ...(asString(record.hostname) ? { hostname: asString(record.hostname) } : {}),
          ...(asString(record.platform) ? { platform: asString(record.platform) } : {}),
          ...(asString(record.role) ? { role: asString(record.role) } : {}),
          ...(asString(record.hostKind) ? { hostKind: asString(record.hostKind) } : {}),
          online: record.online === true,
          ...(asString(record.lastSeen) ? { lastSeen: asString(record.lastSeen) } : {}),
          harnesses,
          ...(hostMetrics !== undefined ? { metrics: hostMetrics } : {}),
        });
      }
      this.hostsCache = hosts;
      this.hostsLoadedAt = Date.now();
      return hosts;
    })();
    this.hostsPromise = pending;
    const clear = (): void => {
      if (this.hostsPromise === pending) this.hostsPromise = null;
    };
    pending.then(clear, clear);
    return pending;
  }

  async sessionFiles(sessionId: string): Promise<AwSessionFile[]> {
    const body = await this.http<{ files?: unknown }>(`/api/v1/sessions/${encodeURIComponent(sessionId)}/files`);
    if (!Array.isArray(body.files)) return [];
    return body.files.flatMap((entry) => {
      const row = asRecord(entry);
      const path = typeof row?.path === "string" ? row.path : "";
      if (path === "") return [];
      const name = typeof row?.name === "string" && row.name !== "" ? row.name : path.split(/[\\/]/).pop() ?? path;
      const turnId = typeof row?.turnId === "string" ? row.turnId : undefined;
      const turnIndex = typeof row?.turnIndex === "number" ? row.turnIndex : undefined;
      return [{ path, name, ...(turnId === undefined ? {} : { turnId }), ...(turnIndex === undefined ? {} : { turnIndex }) }];
    });
  }

  async hostDetails(hostId: string): Promise<AwHostDetails> {
    const body = await this.http<{ details?: unknown }>(`/api/v1/hosts/${encodeURIComponent(hostId)}/details`);
    const details = asRecord(body.details);
    if (details === null) throw new AwRequestError(t("主机监控详情无效。", "Invalid host details response."), "invalid_response", 502, true, body);
    return details as unknown as AwHostDetails;
  }

  selectHost(hostId: string, harnessId?: string): void {
    this.createTarget = { hostId, ...(harnessId ? { harnessId } : {}) };
  }

  selectedHost(): { hostId: string; harnessId?: string } | undefined {
    return this.createTarget === null ? undefined : { ...this.createTarget };
  }

  async listSessions(): Promise<AwSessionRow[]> {
    // Single-flight + TTL: concurrent callers (boot, online event, host filter,
    // sidebar renders) share one request pair instead of a burst.
    const inflight = this.listPromise;
    if (inflight !== null && inflight.version === this.listVersion) return inflight.promise;
    if (this.listLoadedAt > 0 && Date.now() - this.listLoadedAt < SESSIONS_TTL_MS) return this.listCacheRows;
    return this.fetchSessions();
  }

  async refreshSessions(): Promise<AwSessionRow[]> {
    // Bypass the TTL but still join a compatible in-flight read.
    this.listLoadedAt = 0;
    const inflight = this.listPromise;
    if (inflight !== null && inflight.version === this.listVersion) return inflight.promise;
    return this.fetchSessions();
  }

  async searchSessions(query: string, options: AwSessionSearchOptions = {}): Promise<AwSessionSearchPage> {
    const term = query.trim();
    const limit = Math.max(1, Math.trunc(options.limit ?? 20));
    if (term === "") return { rows: [], hasMore: false };
    if (options.signal?.aborted === true) {
      throw new AwRequestError(t("搜索已取消。", "Search cancelled."), "aborted", 0, false);
    }
    const params = new URLSearchParams();
    params.set("query", term);
    params.set("limit", String(limit));
    if (options.cursor !== undefined && options.cursor !== "") params.set("cursor", options.cursor);
    const [body, hosts] = await Promise.all([
      this.http<{ sessions?: unknown; nextCursor?: unknown; hasMore?: unknown }>(
        `/api/v1/sessions?${params.toString()}`,
        options.signal !== undefined ? { signal: options.signal } : {},
      ),
      this.hosts().catch(() => this.hostsCache),
    ]);
    this.hostsCache = hosts;
    const list = Array.isArray(body.sessions) ? body.sessions : [];
    const seen = new Set<string>();
    const rows: AwSessionRow[] = [];
    for (const raw of list) {
      const record = asRecord(raw) as RawSessionView | null;
      if (!record) continue;
      const row = this.rowFromView(record);
      if (row.id === "" || seen.has(row.id)) continue;
      seen.add(row.id);
      rows.push(row);
    }
    const nextCursor = asString(body.nextCursor).trim();
    const hasMore =
      nextCursor !== "" ||
      body.hasMore === true ||
      (body.hasMore !== false && rows.length >= limit);
    return { rows, hasMore, ...(nextCursor !== "" ? { nextCursor } : {}) };
  }

  private fetchSessions(): Promise<AwSessionRow[]> {
    const version = this.listVersion;
    const pending = (async (): Promise<AwSessionRow[]> => {
      const [body, hosts] = await Promise.all([
        // The catalog is the first page only; a future `nextCursor` is
        // tolerated/ignored here (search covers older sessions explicitly).
        this.http<{ sessions?: unknown; nextCursor?: unknown }>("/api/v1/sessions"),
        this.hosts().catch(() => this.hostsCache),
      ]);
      this.hostsCache = hosts;
      const list = Array.isArray(body.sessions) ? body.sessions : [];
      const seen = new Set<string>();
      const rows: AwSessionRow[] = [];
      for (const raw of list) {
        const record = asRecord(raw) as RawSessionView | null;
        if (!record) continue;
        const row = this.rowFromView(record);
        if (seen.has(row.id)) continue;
        seen.add(row.id);
        rows.push(row);
      }
      // The server answer is the whole truth for the catalog: rows missing from
      // it were deleted/archived and must disappear instead of living forever
      // in a grow-only map.
      if (version !== this.listVersion) {
        // A mutation (e.g. archive) happened while this read was in flight: the
        // stale answer must neither be applied nor handed to a caller that would
        // project it, so follow the authoritative newer read instead.
        return this.refreshSessions();
      }
      this.replaceRows(rows);
      this.listCacheRows = rows;
      this.listLoadedAt = Date.now();
      return rows;
    })();
    this.listPromise = { promise: pending, version };
    const clear = (): void => {
      if (this.listPromise?.promise === pending) this.listPromise = null;
    };
    pending.then(clear, clear);
    return pending;
  }

  private replaceRows(rows: readonly AwSessionRow[]): void {
    this.rows.clear();
    for (const row of rows) this.rows.set(row.id, row);
  }

  /** Drop cached catalog/existence answers after a mutation. */
  private invalidateSessionsCache(): void {
    this.listVersion += 1;
    this.listLoadedAt = 0;
    this.listPromise = null;
  }

  private rowFromView(view: RawSessionView): AwSessionRow {
    const id = asString(view.id);
    const hostId = asString(view.hostId);
    const harnessId = asString(view.harnessId);
    const harnessKind = asString(view.harnessKind) || harnessId;
    const hostInfo = this.hostsCache.find((host) => host.id === hostId);
    const harnessInfo = hostInfo?.harnesses.find((harness) => harness.id === harnessId);
    const runtimeState = asString(asRecord(view.runtime)?.state).toLowerCase();
    const latestSeq = Math.max(0, Math.trunc(asNumber(view.latestSeq)));
    const lastReadSeq = Math.max(0, Math.trunc(asNumber(view.lastReadSeq)));
    const unreadRaw = view.unread === true || view.unread === "true";
    const unread = unreadRaw ? Math.max(1, latestSeq - lastReadSeq) : Math.max(0, latestSeq - lastReadSeq);
    const updatedAtIso = asString(view.updatedAt);
    const cwd = asString(view.cwd);
    const title = asString(view.title).trim() || basename(cwd) || id;
    const snippet = asString(view.snippet).trim();
    const capabilities: Record<string, boolean> = harnessInfo ? capabilityMap(harnessInfo.capabilities) : {};
    // queue.v2 is a Server capability, not a Harness one: every session on a
    // queue-enabled Server can use the durable queue.
    if (this.supports("queue.v2")) capabilities.queue = true;
    const row: AwSessionRow = {
      id,
      title,
      cwd,
      harness: harnessKind,
      host: hostId,
      running: runtimeRunning(runtimeState),
      unread,
      updatedAt: asTime(updatedAtIso),
      capabilities,
      hostId,
      ...(asString(view.nativeSessionId) ? { nativeId: asString(view.nativeSessionId) } : {}),
      ...(hostInfo?.name ? { hostName: hostInfo.name } : {}),
      ...(harnessId ? { harnessId } : {}),
      ...(harnessInfo?.displayName ? { harnessName: harnessInfo.displayName } : {}),
      ...(asString(asRecord(harnessInfo?.catalog)?.revision) ? { catalogRevision: asString(asRecord(harnessInfo?.catalog)?.revision) } : {}),
      ...(latestSeq > 0 ? { latestSeq } : {}),
      ...(lastReadSeq > 0 ? { lastReadSeq } : {}),
      archived: view.archived === true,
      ...(asString(view.sourceState) ? { sourceState: asString(view.sourceState) } : {}),
      ...(asString(view.model) ? { model: asString(view.model) } : {}),
      ...(asString(view.reasoningEffort) ? { reasoningEffort: asString(view.reasoningEffort) } : {}),
      ...(asString(view.permissionMode) ? { permissionMode: asString(view.permissionMode) } : {}),
      ...(updatedAtIso ? { updatedAtIso } : {}),
      ...(runtimeState ? { runtime: runtimeState } : {}),
      ...(asString(asRecord(view.runtime)?.reason) ? { runtimeReason: asString(asRecord(view.runtime)?.reason) } : {}),
      ...(snippet !== "" ? { snippet } : {}),
    };
    return row;
  }

  private rowFor(id: string): AwSessionRow {
    return this.rows.get(id) ?? {
      id,
      title: id,
      cwd: "",
      harness: "",
      host: "",
      running: false,
      unread: 0,
      updatedAt: 0,
      capabilities: {},
    };
  }

  private async ensureRow(id: string): Promise<AwSessionRow | undefined> {
    const cached = this.rows.get(id);
    if (cached) return cached;
    try {
      await this.listSessions();
    } catch (error) {
      // An expired session is a hard failure: the caller must go to /login.
      if (error instanceof AwAuthError) throw error;
      // Anything else (offline, transient 5xx) still lets the socket provide
      // content; the row stays sparse instead of failing the open.
    }
    return this.rows.get(id);
  }

  /* ---------------- assets ---------------- */

  async uploadAsset(file: File): Promise<{ assetId: string; url: string }> {
    const form = new FormData();
    form.append("file", file, file.name || "image");
    const body = await this.http<Record<string, unknown>>("/api/v1/assets", { method: "POST", body: form });
    const assetId = asString(body.id);
    const url = asString(body.url);
    if (!assetId) {
      throw new AwRequestError(t("上传服务返回了无效的附件信息。", "The upload service returned invalid attachment data."), "invalid_response", 200, false, body);
    }
    return { assetId, url };
  }

  async readAsset(assetId: string): Promise<{ mime: string; bytes: Uint8Array }> {
    const id = assetId.trim();
    if (id === "") throw new AwRequestError(t("附件 id 无效。", "Invalid attachment id."), "invalid_response", 200, false);
    const body = await this.http<Record<string, unknown>>(`/api/v1/assets/${encodeURIComponent(id)}`);
    const url = asString(body.url);
    if (url === "") {
      throw new AwRequestError(t("附件没有可读取的内容地址。", "The attachment has no readable content URL."), "invalid_response", 200, false, body);
    }
    let response: Response;
    try {
      response = await this.fetchImpl(url, { credentials: "include", cache: "no-store" });
    } catch (error) {
      throw new AwRequestError(
        error instanceof Error && error.message
          ? t(`网络错误：${error.message}`, `Network error: ${error.message}`)
          : t("网络错误，请稍后重试。", "Network error. Please try again."),
        "network_error",
        0,
        true,
      );
    }
    if (!response.ok) {
      throw new AwRequestError(
        t(`附件读取失败（HTTP ${response.status}）。`, `Failed to read the attachment (HTTP ${response.status}).`),
        response.status === 403 ? "asset_forbidden" : `asset_http_${response.status}`,
        response.status,
        response.status >= 500 || response.status === 429,
      );
    }
    const bytes = new Uint8Array(await response.arrayBuffer());
    return { mime: asString(body.mime), bytes };
  }

  async archiveSession(id: string, archived = true): Promise<void> {
    await this.http(`/api/v1/sessions/${encodeURIComponent(id)}/${archived ? "archive" : "unarchive"}`, { method: "POST" });
    // Prune before repainting: the archived row must disappear from the list
    // immediately and can never be served back from the TTL cache.
    this.invalidateSessionsCache();
    this.rows.delete(id);
    this.listCacheRows = this.listCacheRows.filter((row) => row.id !== id);
    // Reconcile with the Server right away; an unarchive re-adds the row.
    void this.refreshSessions().catch(() => undefined);
  }

  /* ---------------- durable host queue ---------------- */

  supports(capability: string): boolean {
    return this.serverCapabilities.has(capability);
  }

  async queueList(sessionId: string): Promise<AwQueueSnapshot> {
    const body = await this.http<Record<string, unknown>>(`/api/v1/sessions/${encodeURIComponent(sessionId)}/queue`);
    const snapshot = parseQueueSnapshot(body);
    if (!snapshot.sessionId) snapshot.sessionId = sessionId;
    return snapshot;
  }

  async queueAdd(
    sessionId: string,
    input: { clientItemId: string; content: AwQueueContentBlock[]; prepend?: boolean },
  ): Promise<AwQueueItem> {
    const body = await this.http<Record<string, unknown>>(`/api/v1/sessions/${encodeURIComponent(sessionId)}/queue`, {
      method: "POST",
      body: JSON.stringify({
        clientItemId: input.clientItemId,
        content: input.content,
        ...(input.prepend === true ? { prepend: true } : {}),
      }),
    });
    return parseQueueItem(body.item);
  }

  async queueEdit(
    sessionId: string,
    itemId: string,
    input: { revision: number; content: AwQueueContentBlock[] },
  ): Promise<AwQueueItem> {
    const body = await this.http<Record<string, unknown>>(
      `/api/v1/sessions/${encodeURIComponent(sessionId)}/queue/${encodeURIComponent(itemId)}`,
      { method: "PATCH", body: JSON.stringify({ revision: input.revision, content: input.content }) },
    );
    return parseQueueItem(body.item);
  }

  async queueRemove(sessionId: string, itemId: string, revision: number): Promise<void> {
    await this.http<Record<string, unknown>>(
      `/api/v1/sessions/${encodeURIComponent(sessionId)}/queue/${encodeURIComponent(itemId)}?revision=${encodeURIComponent(String(revision))}`,
      { method: "DELETE" },
    );
  }

  async queueSteer(sessionId: string, itemId: string, revision: number): Promise<{ commandId: string; itemId: string }> {
    const body = await this.http<Record<string, unknown>>(
      `/api/v1/sessions/${encodeURIComponent(sessionId)}/queue/${encodeURIComponent(itemId)}/steer`,
      { method: "POST", body: JSON.stringify({ revision }) },
    );
    return { commandId: asString(body.commandId), itemId: asString(body.itemId) || itemId };
  }

  async queueRetry(sessionId: string, itemId: string, revision: number): Promise<AwQueueItem> {
    const body = await this.http<Record<string, unknown>>(
      `/api/v1/sessions/${encodeURIComponent(sessionId)}/queue/${encodeURIComponent(itemId)}/retry`,
      { method: "POST", body: JSON.stringify({ revision }) },
    );
    return parseQueueItem(body.item);
  }

  async ensureAuth(): Promise<void> {
    if (this.lastAuthRefreshAt !== 0 && Date.now() - this.lastAuthRefreshAt < 10 * 60_000) return;
    // Probe the access cookie first. Calling /auth/refresh unconditionally would
    // clear a valid ws_session when the refresh cookie is absent (old installs,
    // manual cookie tests, or a rotated-out cookie), turning a healthy session
    // into a logout.
    const timeout = authTimeoutSignal();
    try {
      const response = await this.fetchImpl(`${this.baseUrl}/api/v1/auth/me`, {
        method: "GET",
        credentials: "include",
        cache: "no-store",
        ...(timeout.signal !== undefined ? { signal: timeout.signal } : {}),
      });
      if (response.ok) {
        this.lastAuthRefreshAt = Date.now();
        return;
      }
      if (response.status === 401) await this.refreshAccess();
    } catch {
      // Network failure/timeout: let the real request/socket retry; do not clear auth.
    } finally {
      timeout.clear();
    }
  }

  private refreshAccess(): Promise<AwRefreshOutcome> {
    if (this.refreshPromise !== null) return this.refreshPromise;
    const recent = this.lastRefreshOutcome;
    if (recent !== null && Date.now() - recent.at < REFRESH_OUTCOME_REUSE_MS) {
      return Promise.resolve(recent.outcome);
    }
    const pending = this.runRefresh();
    this.refreshPromise = pending;
    const clear = (): void => {
      if (this.refreshPromise === pending) this.refreshPromise = null;
    };
    void pending.then(clear, clear);
    return pending;
  }

  /**
   * Rotate the refresh cookie. Only an explicit 401/403 from the refresh
   * endpoint (including a missing refresh credential) is an auth rejection;
   * network/timeout/5xx/429 failures are transient and must not be turned into
   * a logout by the caller.
   */
  private async runRefresh(): Promise<AwRefreshOutcome> {
    const timeout = authTimeoutSignal();
    try {
      const response = await this.fetchImpl(`${this.baseUrl}/api/v1/auth/refresh`, {
        method: "POST",
        credentials: "include",
        ...(timeout.signal !== undefined ? { signal: timeout.signal } : {}),
      });
      if (response.ok) {
        this.lastAuthRefreshAt = Date.now();
        this.lastRefreshOutcome = { outcome: "refreshed", at: Date.now() };
        return "refreshed";
      }
      const outcome: AwRefreshOutcome = response.status === 401 || response.status === 403 ? "rejected" : "failed";
      this.lastRefreshOutcome = { outcome, at: Date.now() };
      return outcome;
    } catch {
      this.lastRefreshOutcome = { outcome: "failed", at: Date.now() };
      return "failed";
    } finally {
      timeout.clear();
    }
  }

  private async http<T>(path: string, init: RequestInit = {}): Promise<T> {
    const headers = new Headers(init.headers ?? {});
    const body = init.body;
    if (body !== undefined && !(body instanceof FormData) && !headers.has("Content-Type")) {
      headers.set("Content-Type", "application/json");
    }
    const timeoutMs = init.body instanceof FormData ? 120_000 : 30_000;
    const callerSignal = init.signal;
    const signal = callerSignal ?? AbortSignal.timeout(timeoutMs);
    const send = (): Promise<Response> => this.fetchImpl(`${this.baseUrl}${path}`, { ...init, credentials: "include", headers, cache: "no-store", signal });
    const aborted = (): AwRequestError =>
      new AwRequestError(t("请求已取消。", "Request cancelled."), "aborted", 0, false);
    const networkFailure = (error: unknown): AwRequestError => {
      // Caller cancellation is not a network outage: surface a stable
      // `aborted` code so search/other callers can ignore stale work.
      if (callerSignal?.aborted === true) return aborted();
      return new AwRequestError(
        error instanceof Error && error.message
          ? t(`网络错误：${error.message}`, `Network error: ${error.message}`)
          : t("网络错误，请稍后重试。", "Network error. Please try again."),
        "network_error",
        0,
        true,
      );
    };
    let response: Response;
    try {
      response = await send();
    } catch (error) {
      throw networkFailure(error);
    }
    // Access tokens are short-lived. A 401 while the 30-day refresh cookie is
    // still valid should rotate it once and retry the same request instead of
    // surfacing a transient auth error for every upload/poll.
    if (response.status === 401) {
      const refresh = await this.refreshAccess();
      if (refresh === "refreshed") {
        if (callerSignal?.aborted === true) throw aborted();
        try {
          response = await send();
        } catch (error) {
          throw networkFailure(error);
        }
      } else if (refresh === "failed") {
        // We could not verify the session (refresh endpoint unreachable or
        // failing). Do not turn that into an AwAuthError/logout; callers can
        // retry or the realtime recovery can back off.
        throw new AwRequestError(
          t("无法确认登录状态，请稍后重试。", "Could not verify your session. Please try again."),
          AW_AUTH_UNVERIFIED_CODE,
          response.status,
          true,
        );
      }
      // refresh === "rejected": fall through and surface AwAuthError below.
    }
    const text = typeof response.text === "function" ? await response.text().catch(() => "") : "";
    const parsed = text ? parseJson(text) : undefined;
    if (response.status === 401) {
      throw new AwAuthError(undefined, "unauthenticated", parsed);
    }
    if (!response.ok) {
      const errorRecord = asRecord(asRecord(parsed)?.error) ?? {};
      const code = asString(errorRecord.code) || `http_${response.status}`;
      const message =
        asString(errorRecord.message) ||
        t(`请求失败（HTTP ${response.status}）。`, `Request failed (HTTP ${response.status}).`);
      const retryable = errorRecord.retryable === true || response.status >= 500 || response.status === 429;
      throw new AwRequestError(message, code, response.status, retryable, parsed);
    }
    return (parsed ?? {}) as T;
  }
}

function basename(cwd: string): string {
  const normalized = cwd.replace(/\\/g, "/").replace(/\/+$/, "");
  const separator = normalized.lastIndexOf("/");
  return separator >= 0 ? normalized.slice(separator + 1) : normalized;
}

/* ------------------------------------------------------------------ */
/* Factory                                                           */
/* ------------------------------------------------------------------ */

export function createAwClient(opts: AwClientOptions = {}): AwClient {
  return new AwClientImpl(opts);
}
