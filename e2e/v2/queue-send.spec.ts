import { expect, test } from "@playwright/test";
import { conversation, fetchSessions, findMockSession, sendPrompt, waitForConversation } from "./support/helpers";
import { BASE_URL } from "./support/config";

/** Composer queue-mode sends must use the durable queue, not a second
 * session.send that the Connector rejects with session_busy. */
test("queue-mode send while running is visible and dispatches", async ({ page, request }) => {
  const mock = findMockSession(await fetchSessions(request));
  if (mock === undefined) throw new Error("no mock session");
  await page.goto(`${BASE_URL}/s/${mock.id}`, { waitUntil: "domcontentloaded", timeout: 60_000 });
  await waitForConversation(page, 45_000);
  await page.waitForTimeout(1200);
  const stamp = Date.now().toString(36);
  await sendPrompt(page, `[slow] queue-base-${stamp}`);
  await expect(page.locator('button[aria-label="Stop generating"]').first()).toBeVisible({ timeout: 20_000 });
  await sendPrompt(page, `[auto] queue-target-${stamp}`);
  // The queued message must be visible while the first turn is still running.
  await expect.poll(async () => (await conversation(page).innerText()).includes(`queue-target-${stamp}`), { timeout: 10_000 }).toBe(true);
  const dock = page.locator("[data-queue-dock]").first();
  await expect(dock).toBeVisible({ timeout: 10_000 });
  await expect(dock).toContainText(`queue-target-${stamp}`);
  // After the slow turn finishes the queue dispatches and completes.
  await expect.poll(async () => (await conversation(page).innerText()).includes(`AUTO-OK [auto] queue-target-${stamp}`), { timeout: 30_000 }).toBe(true);
  await expect(page.locator("[data-message-bubble]").filter({ hasText: `[auto] queue-target-${stamp}` })).toHaveCount(1);
});
