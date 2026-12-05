import { expect, test } from "@playwright/test";
import { BASE_URL } from "./support/config";
import { conversation, fetchSessions, findMockSession, sendPrompt, waitForConversation, waitForSessionTree } from "./support/helpers";

/**
 * Busy-enter steering: with the account setting on "steer", a message sent
 * while the mock harness is running is delivered through the connector's native
 * steer path instead of being queued for the next turn.
 */
function runtimeState(row: { runtime?: unknown }): string {
  const value = row.runtime as { state?: unknown } | string | undefined;
  if (typeof value === "string") return value;
  return typeof value?.state === "string" ? value.state : "";
}

test("busy send can steer the active turn", async ({ page, request }) => {
  test.slow();
  await page.goto(`${BASE_URL}/`, { waitUntil: "domcontentloaded", timeout: 60_000 });
  await waitForSessionTree(page, 60_000);
  await page.getByText(/v1-qa-.*@example\.com/).first().click();
  const settings = page.getByRole("dialog").first();
  await expect(settings).toBeVisible({ timeout: 10_000 });
  await settings.locator('[data-aw-busy-enter="queue"]').click();
  await settings.getByRole("button", { name: /关闭|Close/ }).click();

  const mock = findMockSession(await fetchSessions(request));
  if (mock === undefined) throw new Error("no mock session for steer test");
  await page.goto(`${BASE_URL}/s/${mock.id}`, { waitUntil: "domcontentloaded", timeout: 60_000 });
  await waitForConversation(page, 45_000);
  await page.waitForTimeout(1500);
  // The shared mock session may be left running by an earlier test; stop it so
  // the first prompt in this test is a normal queue send.
  const stop = page.locator('button[aria-label="Stop generating"]').first();
  if ((await stop.count()) > 0) {
    await stop.click().catch(() => undefined);
    await stop.waitFor({ state: "hidden", timeout: 20_000 }).catch(() => undefined);
  }

  // Wait until the shared mock session is genuinely idle before starting the
  // slow turn; a stale Stop button is not proof that a new run is active.
  await expect
    .poll(async () => (await fetchSessions(request)).find((row) => row.id === mock.id) ? runtimeState((await fetchSessions(request)).find((row) => row.id === mock.id)!) : "", { timeout: 30_000 })
    .not.toBe("running");
  const stamp = Date.now().toString(36);
  await sendPrompt(page, `[slow] steer-base-${stamp}`);
  await expect
    .poll(async () => (await fetchSessions(request)).find((row) => row.id === mock.id) ? runtimeState((await fetchSessions(request)).find((row) => row.id === mock.id)!) : "", { timeout: 30_000 })
    .toBe("running");
  await page.locator('button[aria-label="Stop generating"]').first().waitFor({ state: "visible", timeout: 30_000 });
  // Flip the setting while the turn is running, then steer immediately (the
  // mock slow turn lasts six seconds; opening the account menu is too slow).
  await page.evaluate(() => localStorage.setItem("waystation.settings.ui-conversation", JSON.stringify({ busyEnter: "steer", revision: 2 })));
  await sendPrompt(page, `steer-target-${stamp}`);
  await expect
    .poll(async () => (await conversation(page).innerText()).includes(`STEER-OK steer-target-${stamp}`), {
      timeout: 30_000,
      message: "steer message was not delivered into the active turn",
    })
    .toBe(true);

  const stopAfter = page.locator('button[aria-label="Stop generating"]').first();
  if ((await stopAfter.count()) > 0) {
    await stopAfter.click().catch(() => undefined);
    await stopAfter.waitFor({ state: "hidden", timeout: 20_000 }).catch(() => undefined);
  }
});
