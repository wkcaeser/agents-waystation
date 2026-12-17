import { expect, test } from "@playwright/test";
import { BASE_URL } from "./support/config";
import { conversation, fetchSessions, findMockSession, waitForConversation } from "./support/helpers";

/** The optimistic user bubble must appear before the Host round-trip settles. */
test("user input appears immediately while the turn is starting", async ({ page, request }) => {
  const mock = findMockSession(await fetchSessions(request));
  if (mock === undefined) throw new Error("no mock session");
  await page.goto(`${BASE_URL}/s/${mock.id}`, { waitUntil: "domcontentloaded", timeout: 60_000 });
  await waitForConversation(page, 45_000);
  const input = page.locator("[data-composer-input]:visible").last();
  await input.click();
  const token = `[auto] LATENCY-${Date.now().toString(36)}`;
  await page.keyboard.type(token, { delay: 5 });
  await page.waitForTimeout(200);
  const send = page.locator(
    'button[aria-label="Send message"], button[aria-label="Steer message"], button[aria-label="Queue message"], button[aria-label="发送消息"], button[aria-label="插话发送"], button[aria-label="排队发送"]',
  ).first();
  await expect(send).toBeEnabled({ timeout: 10_000 });
  const started = Date.now();
  await send.click();
  await expect
    .poll(
      async () => {
        const text = await conversation(page).innerText();
        return text.includes(token);
      },
      { timeout: 3_000, message: "optimistic user bubble did not appear within 3s" },
    )
    .toBe(true);
  expect(Date.now() - started).toBeLessThan(3_000);
  // The optimistic bubble must survive the assistant result; it is retired only
  // when the durable user message replaces it.
  await expect
    .poll(async () => (await conversation(page).innerText()).includes(`AUTO-OK ${token}`), { timeout: 20_000 })
    .toBe(true);
  await expect(page.locator("[data-message-bubble]").filter({ hasText: token })).toHaveCount(1);
  // [auto] completes immediately, so this test leaves no active turn behind.
});
