// Email-verification state shared by every Waystation surface.
//
// The account is created unverified when SMTP is configured. Until the user
// opens the one-time link, Host pairing is rejected with
// `email_verification_required`, so the client keeps a small controller that
// (a) knows whether the signed-in account is verified and (b) re-sends the
// verification email with the server's cooldown. It is deliberately framework
// free; the React surfaces subscribe through `useSyncExternalStore`.

import type { AwClient } from "./aw-client";

export type VerificationStatus = "unknown" | "verified" | "unverified";

export type VerificationNotice = "idle" | "sent" | "rate_limited" | "delivery_failed" | "unsupported" | "error";

export interface VerificationSnapshot {
  status: VerificationStatus;
  email: string;
  sending: boolean;
  /** Epoch milliseconds before which the server rejects a resend. */
  cooldownUntil: number;
  notice: VerificationNotice;
  detail: string;
}

export interface VerificationController {
  getSnapshot(): VerificationSnapshot;
  subscribe(listener: () => void): () => void;
  /** Re-read /auth/me. Safe to call often; failures keep the last state. */
  refresh(): Promise<void>;
  /** Send a fresh verification link unless a cooldown or a request is active. */
  resend(): Promise<void>;
  /** Install focus/visibility listeners that refresh after the link is opened. */
  start(): void;
  dispose(): void;
}

const FALLBACK_COOLDOWN_SECONDS = 60;

export function createVerificationController(
  client: AwClient,
  options: { now?: () => number } = {},
): VerificationController {
  const now = options.now ?? Date.now;
  let snapshot: VerificationSnapshot = {
    status: "unknown",
    email: "",
    sending: false,
    cooldownUntil: 0,
    notice: "idle",
    detail: "",
  };
  const listeners = new Set<() => void>();
  const cleanups: Array<() => void> = [];
  let started = false;
  let disposed = false;

  const set = (patch: Partial<VerificationSnapshot>): void => {
    if (disposed) return;
    snapshot = { ...snapshot, ...patch };
    for (const listener of [...listeners]) listener();
  };

  const refresh = async (): Promise<void> => {
    if (disposed) return;
    try {
      const me = await client.me();
      if (disposed) return;
      set({
        status: me.emailVerified === false ? "unverified" : "verified",
        email: me.email ?? snapshot.email,
      });
    } catch (error) {
      // The boot gate owns 401 handling; any other failure is transient and
      // must not hide a reminder the user still needs.
      if (errorCode(error) === "unauthenticated") return;
    }
  };

  const resend = async (): Promise<void> => {
    if (disposed || snapshot.sending || snapshot.status === "verified") return;
    if (snapshot.cooldownUntil > now()) return;
    const request = client.resendEmailVerification;
    if (typeof request !== "function") {
      set({ notice: "unsupported", detail: "" });
      return;
    }
    set({ sending: true, notice: "idle", detail: "" });
    try {
      const result = await request.call(client);
      const seconds = result.resendAfterSeconds > 0 ? result.resendAfterSeconds : FALLBACK_COOLDOWN_SECONDS;
      set({ sending: false, notice: "sent", cooldownUntil: now() + seconds * 1000 });
    } catch (error) {
      switch (errorCode(error)) {
        case "email_already_verified":
          set({ sending: false, status: "verified", notice: "idle", detail: "" });
          return;
        case "verification_rate_limited":
          set({ sending: false, notice: "rate_limited", cooldownUntil: now() + FALLBACK_COOLDOWN_SECONDS * 1000 });
          return;
        case "email_delivery_failed":
          set({ sending: false, notice: "delivery_failed" });
          return;
        case "unauthenticated":
          set({ sending: false, status: "unknown" });
          return;
        default:
          set({
            sending: false,
            notice: "error",
            detail: error instanceof Error ? error.message : String(error),
          });
      }
    }
  };

  const onFocus = (): void => {
    void refresh();
  };
  const onVisibility = (): void => {
    if (typeof document !== "undefined" && document.visibilityState === "visible") void refresh();
  };

  const start = (): void => {
    if (started || disposed) return;
    started = true;
    void refresh();
    if (typeof window !== "undefined") {
      window.addEventListener("focus", onFocus);
      cleanups.push(() => window.removeEventListener("focus", onFocus));
    }
    if (typeof document !== "undefined") {
      document.addEventListener("visibilitychange", onVisibility);
      cleanups.push(() => document.removeEventListener("visibilitychange", onVisibility));
    }
  };

  const dispose = (): void => {
    disposed = true;
    started = false;
    for (const cleanup of cleanups.splice(0)) cleanup();
    listeners.clear();
  };

  return {
    getSnapshot: () => snapshot,
    subscribe: (listener) => {
      listeners.add(listener);
      return () => {
        listeners.delete(listener);
      };
    },
    refresh,
    resend,
    start,
    dispose,
  };
}

function errorCode(error: unknown): string {
  if (typeof error !== "object" || error === null) return "";
  const candidate = error as { code?: unknown };
  return typeof candidate.code === "string" ? candidate.code : "";
}
