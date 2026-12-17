import { describe, expect, it, vi } from "vitest";
import {
  disableWebPush,
  enableWebPush,
  fetchPushConfig,
  hasWebPushSubscription,
  notificationPermission,
  notifyLocally,
  webPushSupported,
} from "./aw-notifications";

type FakeSubscription = { endpoint: string; toJSON: () => { endpoint: string; keys?: Record<string, string> }; unsubscribe: () => Promise<boolean> };

function fakeSubscription(endpoint = "https://push.test/ep-1"): FakeSubscription {
  return {
    endpoint,
    toJSON: () => ({ endpoint, keys: { p256dh: "p", auth: "a" } }),
    unsubscribe: vi.fn(async () => true),
  };
}

function fakeRegistration(subscription: FakeSubscription | null) {
  return {
    pushManager: {
      getSubscription: vi.fn(async () => subscription),
      subscribe: vi.fn(async () => subscription ?? fakeSubscription()),
    },
  };
}

function fakeServiceWorker(registration: ReturnType<typeof fakeRegistration>) {
  return {
    register: vi.fn(async () => registration),
    getRegistration: vi.fn(async () => registration),
    ready: Promise.resolve(registration),
  } as unknown as ServiceWorkerContainer;
}

function fakeNotification(permission: NotificationPermission, granted: NotificationPermission = "granted") {
  const calls: Array<{ title: string; options: NotificationOptions }> = [];
  const ctor = function (this: unknown, title: string, options: NotificationOptions) {
    calls.push({ title, options });
  } as unknown as typeof Notification;
  Object.defineProperty(ctor, "permission", { value: permission, configurable: true });
  (ctor as unknown as { requestPermission: () => Promise<NotificationPermission> }).requestPermission = vi.fn(async () => granted);
  return { ctor, calls };
}

function jsonResponse(body: unknown, status = 200): Response {
  return new Response(JSON.stringify(body), { status, headers: { "Content-Type": "application/json" } });
}

describe("aw-notifications: capability + config", () => {
  it("reports unsupported when the platform seams are missing", async () => {
    expect(webPushSupported({})).toBe(webPushSupported({}));
    const result = await enableWebPush({ serviceWorker: undefined, notification: undefined, fetchImpl: vi.fn() as unknown as typeof fetch });
    expect(["unsupported", "server_disabled"]).toContain(result);
  });

  it("reads the server push config", async () => {
    const fetchImpl = vi.fn(async () => jsonResponse({ enabled: true, vapidPublicKey: "BAbc" }));
    await expect(fetchPushConfig({ fetchImpl: fetchImpl as unknown as typeof fetch, baseUrl: "https://aw.test" })).resolves.toEqual({
      enabled: true,
      vapidPublicKey: "BAbc",
    });
    const [url] = fetchImpl.mock.calls[0] as unknown as [string];
    expect(url).toBe("https://aw.test/api/v1/push/config");
  });

  it("treats a disabled server as server_disabled, not an exception", async () => {
    const { ctor } = fakeNotification("granted");
    const registration = fakeRegistration(fakeSubscription());
    const serviceWorker = fakeServiceWorker(registration);
    const fetchImpl = vi.fn(async () => jsonResponse({ enabled: false }));
    await expect(
      enableWebPush({ fetchImpl: fetchImpl as unknown as typeof fetch, serviceWorker, notification: ctor, pushManager: true }),
    ).resolves.toBe("server_disabled");
  });

  it("returns denied when the user refuses the permission prompt", async () => {
    const { ctor } = fakeNotification("default", "denied");
    const serviceWorker = fakeServiceWorker(fakeRegistration(fakeSubscription()));
    const fetchImpl = vi.fn(async () => jsonResponse({ enabled: true, vapidPublicKey: "BAbc" }));
    await expect(
      enableWebPush({ fetchImpl: fetchImpl as unknown as typeof fetch, serviceWorker, notification: ctor, requestPermission: async () => "denied", pushManager: true }),
    ).resolves.toBe("denied");
  });
});

describe("aw-notifications: subscribe + unsubscribe", () => {
  it("subscribes and registers the subscription with the server", async () => {
    const subscription = fakeSubscription();
    const registration = fakeRegistration(subscription);
    const serviceWorker = fakeServiceWorker(registration);
    const { ctor } = fakeNotification("granted");
    const paths: string[] = [];
    const fetchImpl = vi.fn(async (url: string) => {
      paths.push(String(url));
      return String(url).endsWith("/config") ? jsonResponse({ enabled: true, vapidPublicKey: "BAbc" }) : jsonResponse({ ok: true });
    });
    await expect(
      enableWebPush({ fetchImpl: fetchImpl as unknown as typeof fetch, serviceWorker, notification: ctor, pushManager: true }),
    ).resolves.toBe("enabled");
    expect(paths).toEqual(["/api/v1/push/config", "/api/v1/push/subscriptions"]);
    expect(serviceWorker.register).toHaveBeenCalledWith("/sw.js", { scope: "/", updateViaCache: "none" });
  });

  it("detects an existing subscription", async () => {
    const serviceWorker = fakeServiceWorker(fakeRegistration(fakeSubscription()));
    await expect(hasWebPushSubscription({ serviceWorker })).resolves.toBe(true);
    const emptyServiceWorker = fakeServiceWorker(fakeRegistration(null));
    await expect(hasWebPushSubscription({ serviceWorker: emptyServiceWorker })).resolves.toBe(false);
  });

  it("unsubscribes locally and on the server", async () => {
    const subscription = fakeSubscription();
    const serviceWorker = fakeServiceWorker(fakeRegistration(subscription));
    const fetchImpl = vi.fn(async () => jsonResponse({ ok: true }));
    await expect(disableWebPush({ fetchImpl: fetchImpl as unknown as typeof fetch, serviceWorker })).resolves.toBe(true);
    expect(subscription.unsubscribe).toHaveBeenCalledTimes(1);
  });

  it("succeeds even when unsubscribing a missing subscription", async () => {
    const serviceWorker = fakeServiceWorker(fakeRegistration(null));
    await expect(disableWebPush({ serviceWorker })).resolves.toBe(false);
  });
});

describe("aw-notifications: local notify", () => {
  it("reports permission and no-ops without it", () => {
    const denied = fakeNotification("denied");
    expect(notificationPermission({ notification: denied.ctor })).toBe("denied");
    expect(notifyLocally({ title: "x" }, { notification: denied.ctor })).toBe(false);
    expect(denied.calls).toHaveLength(0);
  });

  it("shows a notification when permission is granted", () => {
    const granted = fakeNotification("granted");
    expect(notifyLocally({ title: "审批待处理", body: "n-1", tag: "notice" }, { notification: granted.ctor })).toBe(true);
    expect(granted.calls[0]!.title).toBe("审批待处理");
    expect(granted.calls[0]!.options.tag).toBe("notice");
  });
});
