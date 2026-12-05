import { expect, test } from "@playwright/test";
import { BASE_URL } from "./support/config";
import { waitForSessionTree } from "./support/helpers";

/**
 * Host resource monitoring: the compact metrics line under each Host must be
 * fed by the Connector summary frame, and opening the Host must fetch the full
 * on-demand detail view (processes/Docker) through the Server.
 */
test.describe("host monitoring", () => {
  test("host row shows live metrics and opens the full monitor dialog", async ({ page }) => {
    test.slow();
    await page.goto(`${BASE_URL}/`, { waitUntil: "domcontentloaded", timeout: 60_000 });
    await waitForSessionTree(page, 60_000);
    const hostRow = page.getByRole("treeitem").filter({ hasText: /wk-2c2g/ }).first();
    await expect(hostRow).toBeVisible({ timeout: 30_000 });
    // The connector samples immediately; allow one 5s poll + margin.
    await expect(hostRow).toContainText(/CPU\s+[0-9.]+%/, { timeout: 30_000 });
    await expect(hostRow).toContainText(/MEM\s+[0-9.]+%/);
    await expect(hostRow).toContainText(/LOAD\s+/);
    await expect(hostRow).toContainText(/DISK\s+[0-9.]+%/);

    await hostRow.click();
    const dialog = page.getByRole("dialog", { name: "Host details" });
    await expect(dialog).toBeVisible({ timeout: 15_000 });
    await expect(dialog.getByText("CPU", { exact: true })).toBeVisible({ timeout: 20_000 });
    await expect(dialog.getByText("Memory", { exact: true })).toBeVisible();
    await expect(dialog.getByText("Load", { exact: true })).toBeVisible();
    await expect(dialog.getByText("Disks", { exact: true })).toBeVisible();

    await dialog.getByRole("button", { name: "Processes" }).click();
    await expect(dialog.getByText("PID", { exact: true })).toBeVisible({ timeout: 20_000 });
    await expect(dialog.getByPlaceholder("Search processes…")).toBeVisible();

    await dialog.getByRole("button", { name: "Docker" }).click();
    // CI runners often cannot reach the Docker daemon; the tab must still
    // render an explicit error instead of hanging/blank.
    await expect(dialog.getByText(/Containers ·|Docker unavailable|Docker 不可用|Docker daemon|not installed|not reachable/i)).toBeVisible({ timeout: 20_000 });

    await dialog.getByRole("button", { name: "Close" }).click();
    await expect(dialog).toBeHidden();
  });
});
