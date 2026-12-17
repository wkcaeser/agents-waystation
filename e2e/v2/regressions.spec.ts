import { readFileSync } from "node:fs";
import { expect, test, type Page } from "@playwright/test";
import { BASE_URL, SEED, SERVER_LOG, STORAGE_STATE, seededAnswer, seededPrompt } from "./support/config";
import {
  countOccurrences,
  fetchSessions,
  findMockSession,
  readAccount,
  sendPrompt,
  waitForConversation,
  waitForConversationText,
  waitForSessionTree,
} from "./support/helpers";

/**
 * v2 regression smoke:
 *  - 375px viewport of the write-path flow (mobile);
 *  - account-switch device identity: the per-account
 *    `waystation.deviceId:<userId>` key is used and differs across accounts;
 *  - empty / one-turn sessions must not offer "Load earlier".
 */

function loadEarlier(page: Page) {
  return page.getByRole("button", { name: "Load earlier" });
}

test.describe("375px viewport", () => {
  test.use({ viewport: { width: 375, height: 812 } });

  test("mobile flow renders and sends without layout overflow", async ({ page }) => {
    const errors: string[] = [];
    page.on("pageerror", (error) => errors.push(`pageerror: ${String(error).slice(0, 300)}`));
    page.on("console", (message) => {
      if (message.type() === "error") errors.push(`console: ${message.text().slice(0, 300)}`);
    });

    const rows = await fetchSessions(page.request);
    const mock = findMockSession(rows);
    if (mock === undefined) throw new Error("no mock-harness session in the REST catalog");

    await page.goto(`${BASE_URL}/s/${mock.id}`, { waitUntil: "domcontentloaded", timeout: 60_000 });
    await waitForConversation(page, 45_000);
    await page
      .waitForFunction(
        () => (document.querySelector('[data-slot="main.conversation"]')?.innerText ?? "").length > 20,
        undefined,
        { timeout: 45_000 },
      )
      .catch(() => undefined);

    const stamp = Date.now().toString(36);
    await sendPrompt(page, `[auto] e2e-mobile-${stamp}`);
    await waitForConversationText(page, `AUTO-OK [auto] e2e-mobile-${stamp}`, 45_000);
    expect(countOccurrences(await page.locator('[data-slot="main.conversation"]').innerText(), `AUTO-OK [auto] e2e-mobile-${stamp}`)).toBe(1);

    const layout = await page.evaluate(() => ({
      innerWidth: window.innerWidth,
      scrollWidth: document.documentElement.scrollWidth,
      bodyWidth: document.body.scrollWidth,
    }));
    expect(layout.innerWidth).toBe(375);
    expect(layout.scrollWidth, `horizontal overflow at 375px: ${JSON.stringify(layout)}`).toBeLessThanOrEqual(377);
    expect(layout.bodyWidth).toBeLessThanOrEqual(377);
    await expect(page.locator('[data-composer-input]:visible').last()).toBeVisible();
    expect(errors, `page/console errors: ${errors.join(" | ")}`).toEqual([]);
  });
});

test.describe("account switch device identity", () => {
  test("per-account deviceId localStorage key differs across accounts", async ({ page }) => {
    test.slow();
    const first = readAccount();
    if (!first.userId) throw new Error("QA account file has no userId");

    // Warm the first account: boot the app and open a session so both the REST
    // client and the v2 socket have minted their device identity.
    await page.goto(`${BASE_URL}/`, { waitUntil: "domcontentloaded", timeout: 60_000 });
    await waitForSessionTree(page, 60_000);
    const rows = await fetchSessions(page.request);
    const mock = findMockSession(rows);
    if (mock !== undefined) {
      await page.goto(`${BASE_URL}/s/${mock.id}`, { waitUntil: "domcontentloaded", timeout: 60_000 });
      await waitForConversation(page, 45_000);
    }
    const keyFor = (userId: string) => `waystation.deviceId:${userId}`;
    const key1 = keyFor(first.userId);
    const device1 = await page.evaluate((key) => window.localStorage.getItem(key), key1);
    expect(device1, `first account did not mint ${key1}`).toBeTruthy();

    // Register + verify a second test account through the isolated stack's REST
    // API (development email-log fallback; no SMTP on the test stack).
    const second = await registerSecondAccount(page);
    expect(second.userId).not.toBe(first.userId);

    // Drive the login through the same browser context so it is a real account
    // switch, not a second isolated storage partition.
    const switched = await page.evaluate(
      async ({ email, password }) => {
        const response = await fetch("/api/v1/auth/login", {
          method: "POST",
          headers: { "Content-Type": "application/json" },
          credentials: "same-origin",
          body: JSON.stringify({
            email,
            password,
            deviceId: `e2e-switch-${Date.now().toString(36)}`,
            deviceName: "e2e switch",
            platform: "web",
          }),
        });
        const body = (await response.json()) as { user?: { id?: string } };
        return { status: response.status, userId: body.user?.id ?? "" };
      },
      { email: second.email, password: second.password },
    );
    expect(switched.status).toBe(200);
    expect(switched.userId).toBe(second.userId);

    // The second account has no paired host, so there is no session tree. The
    // device identity is minted by the v2 socket: open any session URL (the
    // server rejects it as not-found for this account) to make the client
    // connect, then read the account-scoped key.
    await page.goto(`${BASE_URL}/s/${SEED.oneTurnSessionId}`, { waitUntil: "domcontentloaded", timeout: 60_000 });
    await page.waitForTimeout(3000);
    const key2 = keyFor(second.userId);
    await expect
      .poll(async () => page.evaluate((key) => window.localStorage.getItem(key), key2), {
        timeout: 30_000,
        message: `second account did not mint ${key2}`,
      })
      .toBeTruthy();
    const device2 = await page.evaluate((key) => window.localStorage.getItem(key), key2);
    expect(device2, `second account did not mint ${key2}`).toBeTruthy();
    expect(device2, `deviceId was reused across accounts: ${device1}`).not.toBe(device1);

    // The legacy un-scoped key must not be the shared identity for both
    // accounts (that was the original account-switch bug).
    const legacy = await page.evaluate(() => window.localStorage.getItem("waystation.deviceId"));
    expect(legacy === null || legacy === "" || (legacy !== device1 && legacy !== device2)).toBe(true);
  });
});

test.describe("load earlier visibility", () => {
  test("one-turn session shows no Load earlier", async ({ page }) => {
    await page.goto(`${BASE_URL}/s/${SEED.oneTurnSessionId}`, { waitUntil: "domcontentloaded", timeout: 60_000 });
    await waitForConversation(page, 45_000);
    await waitForConversationText(page, seededPrompt(1), 45_000);
    await waitForConversationText(page, seededAnswer(1), 45_000);
    await expect(loadEarlier(page)).toHaveCount(0, { timeout: 10_000 });
  });

  test("empty session shows no Load earlier (and no blank error page)", async ({ page }) => {
    await page.goto(`${BASE_URL}/s/${SEED.emptySessionId}`, { waitUntil: "domcontentloaded", timeout: 60_000 });
    await waitForConversation(page, 45_000);
    await page.waitForTimeout(3000);
    await expect(loadEarlier(page)).toHaveCount(0);
    const text = await page.locator('[data-slot="main.conversation"]').innerText();
    expect(text.length, "empty session rendered a blank conversation").toBeGreaterThan(0);
  });
});

/**
 * Create a second, throwaway test account through the isolated server.
 *
 * Registration requires email verification; the test stack runs with
 * WAYSTATION_SMTP_URL="" so the server writes the link to its log (same
 * fallback scripts/e2e-stack.sh uses). The token is never printed.
 */
async function registerSecondAccount(page: Page): Promise<{ email: string; password: string; userId: string }> {
  const stamp = Date.now().toString(36);
  const email = `e2e-v2-account-${stamp}@example.com`;
  const password = "password123";
  const linksBefore = verificationLinks().length;

  const register = await page.request.post(`${BASE_URL}/api/v1/auth/register`, {
    data: {
      email,
      password,
      displayName: "E2E v2 account 2",
      deviceId: `e2e-v2-account-${stamp}`,
      deviceName: "e2e v2 account 2",
      platform: "web",
    },
  });
  expect([200, 201]).toContain(register.status());

  let link = "";
  for (let attempt = 0; attempt < 60 && link === ""; attempt += 1) {
    const links = verificationLinks();
    if (links.length > linksBefore) link = links[links.length - 1]!;
    else await page.waitForTimeout(250);
  }
  if (link === "") throw new Error(`verification link did not appear in ${SERVER_LOG} within 15s`);
  const verified = await page.request.get(link, { maxRedirects: 0 });
  expect([200, 302]).toContain(verified.status());

  const login = await page.request.post(`${BASE_URL}/api/v1/auth/login`, {
    data: {
      email,
      password,
      deviceId: `e2e-v2-account-login-${stamp}`,
      deviceName: "e2e v2 account 2",
      platform: "web",
    },
  });
  expect(login.status()).toBe(200);
  const body = (await login.json()) as { user?: { id?: string } };
  const userId = body.user?.id ?? "";
  expect(userId).not.toBe("");
  return { email, password, userId };
}

function verificationLinks(): string[] {
  try {
    return [...readFileSync(SERVER_LOG, "utf8").matchAll(/link="([^"]+)"/g)].map((match) => match[1]!);
  } catch {
    return [];
  }
}
