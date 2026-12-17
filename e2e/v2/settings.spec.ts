import { expect, test } from "@playwright/test";
import { BASE_URL } from "./support/config";
import { waitForSessionTree } from "./support/helpers";

test.describe("composer settings", () => {
  test("busy-enter behavior is configurable from the account settings", async ({ page }) => {
    await page.goto(`${BASE_URL}/`, { waitUntil: "domcontentloaded", timeout: 60_000 });
    await waitForSessionTree(page, 60_000);
    await page.getByText(/v1-qa-.*@example\.com/).first().click();
    const dialog = page.getByRole("dialog").first();
    await expect(dialog).toBeVisible({ timeout: 10_000 });
    await expect(dialog.getByText(/^(设置|Settings)$/)).toBeVisible();
    await expect(dialog.getByText(/繁忙时的发送|While the agent is busy/)).toBeVisible();
    await dialog.locator('[data-aw-busy-enter="steer"]').click();
    await expect(dialog.locator('[data-aw-busy-enter="steer"]')).toHaveAttribute("aria-pressed", "true");
    const stored = await page.evaluate(() => localStorage.getItem("waystation.settings.ui-conversation"));
    expect(stored).toContain('"steer"');
    await dialog.getByRole("button", { name: /关闭|Close/ }).click();
    await page.getByText(/v1-qa-.*@example\.com/).first().click();
    await expect(page.getByRole("dialog").first().locator('[data-aw-busy-enter="steer"]')).toHaveAttribute("aria-pressed", "true");
  });
});
