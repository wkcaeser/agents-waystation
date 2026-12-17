import { expect, test } from "@playwright/test";
import { BASE_URL } from "./support/config";
import { readAccount, waitForSessionTree } from "./support/helpers";

/**
 * The account badge must reflect the real shared realtime connection. It used to
 * stay "Offline/disconnected" on the home screen because the v2 socket only
 * connected lazily when the first session was opened; boot now opens the shared
 * channel eagerly, so the badge reports Connected without clicking a session.
 */
test.describe("account status", () => {
  test("reports connected at boot before any session is opened", async ({ page }) => {
    const account = readAccount();
    await page.goto(`${BASE_URL}/`, { waitUntil: "domcontentloaded", timeout: 60_000 });
    await waitForSessionTree(page, 60_000);

    const accountTrigger = page.getByText(account.email, { exact: false }).last();
    await expect(accountTrigger).toBeVisible({ timeout: 20_000 });
    await accountTrigger.click();
    const dialog = page.getByRole("dialog", { name: "Account" });
    await expect(dialog).toBeVisible({ timeout: 10_000 });
    await expect
      .poll(async () => (await dialog.innerText()).replace(/\s+/g, " "), { timeout: 20_000 })
      .toMatch(/(已连接|Connected).*(connected|online)/i);
  });
});
