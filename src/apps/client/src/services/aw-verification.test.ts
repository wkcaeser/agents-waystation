import { describe, expect, it, vi } from "vitest";
import { AwRequestError, type AwClient } from "./aw-client";
import { createVerificationController } from "./aw-verification";

function fakeClient(options: {
  me?: { id: string; email?: string; emailVerified?: boolean };
  resend?: () => Promise<{ expiresIn: number; resendAfterSeconds: number }>;
}): AwClient {
  const me = options.me ?? { id: "user-1", email: "user@example.test", emailVerified: false };
  return {
    me: vi.fn(async () => me),
    resendEmailVerification: options.resend ? vi.fn(options.resend) : undefined,
  } as unknown as AwClient;
}

function rateLimited(): Error {
  return new AwRequestError("too many", "verification_rate_limited", 429, true);
}

describe("verification controller", () => {
  it("marks an unverified account and exposes its email", async () => {
    const controller = createVerificationController(fakeClient({}));
    await controller.refresh();
    expect(controller.getSnapshot()).toMatchObject({
      status: "unverified",
      email: "user@example.test",
    });
  });

  it("treats a missing emailVerified flag as verified (older servers)", async () => {
    const controller = createVerificationController(fakeClient({ me: { id: "user-1", email: "x@example.test" } }));
    await controller.refresh();
    expect(controller.getSnapshot().status).toBe("verified");
  });

  it("re-sends once and honours the server cooldown", async () => {
    let clock = 1_000_000;
    const resend = vi.fn(async () => ({ expiresIn: 86_400, resendAfterSeconds: 60 }));
    const controller = createVerificationController(fakeClient({ resend }), { now: () => clock });
    await controller.refresh();
    await controller.resend();
    expect(resend).toHaveBeenCalledTimes(1);
    expect(controller.getSnapshot()).toMatchObject({
      status: "unverified",
      sending: false,
      notice: "sent",
      cooldownUntil: clock + 60_000,
    });

    clock += 30_000;
    await controller.resend();
    expect(resend).toHaveBeenCalledTimes(1);

    clock += 31_000;
    await controller.resend();
    expect(resend).toHaveBeenCalledTimes(2);
  });

  it("absorbs a server-side rate limit into a cooldown", async () => {
    let clock = 5_000;
    const controller = createVerificationController(
      fakeClient({
        resend: async () => {
          throw rateLimited();
        },
      }),
      { now: () => clock },
    );
    await controller.refresh();
    await controller.resend();
    expect(controller.getSnapshot()).toMatchObject({ notice: "rate_limited", cooldownUntil: clock + 60_000 });
  });

  it("turns into verified when the server says it is already verified", async () => {
    const controller = createVerificationController(
      fakeClient({
        resend: async () => {
          throw new AwRequestError("already", "email_already_verified", 409, false);
        },
      }),
    );
    await controller.refresh();
    await controller.resend();
    expect(controller.getSnapshot().status).toBe("verified");
    expect(controller.getSnapshot().notice).toBe("idle");
  });

  it("reports delivery failures without pretending to be verified", async () => {
    const controller = createVerificationController(
      fakeClient({
        resend: async () => {
          throw new AwRequestError("delivery", "email_delivery_failed", 502, true);
        },
      }),
    );
    await controller.refresh();
    await controller.resend();
    expect(controller.getSnapshot()).toMatchObject({ status: "unverified", notice: "delivery_failed" });
  });

  it("does not resend for an already verified account", async () => {
    const resend = vi.fn(async () => ({ expiresIn: 86_400, resendAfterSeconds: 60 }));
    const controller = createVerificationController(
      fakeClient({ me: { id: "user-1", emailVerified: true }, resend }),
    );
    await controller.refresh();
    await controller.resend();
    expect(resend).not.toHaveBeenCalled();
  });

  it("disposes listeners and ignores later refreshes", async () => {
    const controller = createVerificationController(fakeClient({}));
    const listener = vi.fn();
    controller.subscribe(listener);
    controller.dispose();
    await controller.refresh();
    expect(listener).not.toHaveBeenCalled();
  });
});
