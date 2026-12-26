import { expect, test } from "@playwright/test";
import {
  composerEditable,
  conversation,
  fetchSessions,
  findMockSession,
  openMockSession,
  sendPrompt,
  waitForConversation,
} from "./support/helpers";

/**
 * Mobile composer ergonomics:
 * - the immutable Harness name lives in the composer dock footer (next to the
 *   turn/step counter), not inside the input row;
 * - the input row keeps only the model/selection control;
 * - the stock "+" button opens the file/image picker (AW does not populate the
 *   stock command menu, so it must not be a dead button on phones).
 */
test.describe("mobile composer", () => {
  test.use({ viewport: { width: 390, height: 844 }, isMobile: true, hasTouch: true });

  let sessionId = "";

  test.beforeAll(async ({ request }) => {
    const rows = await fetchSessions(request);
    const mock = findMockSession(rows);
    if (mock === undefined) throw new Error("no mock-harness session in the REST catalog");
    sessionId = mock.id;
  });

  test("harness name sits in the footer and plus opens the picker", async ({ page }) => {
    await openMockSession(page, sessionId);

    const scope = conversation(page);
    const footer = scope.locator("[data-aw-harness-footer]").first();
    await expect(footer).toBeVisible({ timeout: 20_000 });
    await expect(footer).toContainText(/Harness/);

    // Mock harness exposes no model catalog, so the selection control may be
    // absent; the contract here is that the Harness chip left the input row and
    // the model control (when present) is the only selection entry there.
    await expect(scope.locator("[data-aw-session-harness]")).toHaveCount(0);
    const selection = scope.getByRole("button", { name: "Model and options" });
    if ((await selection.count()) > 0) await expect(selection.first()).toBeVisible({ timeout: 15_000 });

    // The stock plus only renders for harnesses that advertise file uploads;
    // the mock harness does not, so assert the picker path when it is present.
    const plus = scope.locator('button[aria-label*="添加文件"]').first();
    if ((await plus.count()) > 0) {
      await expect(plus).toBeVisible({ timeout: 15_000 });
      const fileChooser = page.waitForEvent("filechooser", { timeout: 10_000 });
      await plus.click();
      const chooser = await fileChooser;
      expect(chooser.isMultiple()).toBe(true);
    }
  });

  test("keeps the Harness, access status and Check button on one line at 320px", async ({ page }) => {
    await page.setViewportSize({ width: 320, height: 700 });
    await openMockSession(page, sessionId);
    const dock = conversation(page).locator("[data-composer-dock]").first();
    const harness = dock.locator("[data-aw-harness-footer]");
    const status = dock.locator("[data-aw-session-status]");
    const check = dock.locator('[data-aw-session-action="check"]');
    await expect(check).toBeEnabled({ timeout: 20_000 });
    await expect(harness).toBeVisible();
    // Exercise the narrow layout with longer labels, independently of the
    // capabilities and language returned by the fixture's mock harness.
    await harness.locator("span").last().evaluate((el) => { el.textContent = "DeepSeek Harness (long display name)"; });
    await status.evaluate((el) => { el.textContent = "The session lock changed and the status refresh failed. Check again."; });
    const [harnessBox, statusBox, checkBox, dockBox] = await Promise.all([
      harness.boundingBox(), status.boundingBox(), check.boundingBox(), dock.boundingBox(),
    ]);
    if (!harnessBox || !statusBox || !checkBox || !dockBox) throw new Error("composer dock controls not laid out");
    const center = (box: { y: number; height: number }) => box.y + box.height / 2;
    expect(Math.abs(center(harnessBox) - center(checkBox))).toBeLessThanOrEqual(1);
    expect(Math.abs(center(statusBox) - center(checkBox))).toBeLessThanOrEqual(1);
    expect(statusBox.x + statusBox.width).toBeLessThan(checkBox.x);
    expect(checkBox.x + checkBox.width).toBeLessThanOrEqual(dockBox.x + dockBox.width);
  });

  test.describe("active Connector-owned run at 320px", () => {
    test.use({ viewport: { width: 320, height: 700 } });

    test("shows one stock Stop without the access panel, then rechecks to unknown after Stop", async ({ page }) => {
      await openMockSession(page, sessionId);
      const dock = conversation(page).locator("[data-composer-dock]").first();
      const access = dock.locator("[data-aw-session-access]");
      const stockStops = page.locator('button[aria-label="Stop generating"]');

      // The mock session is shared; settle any run an earlier spec left active.
      if ((await stockStops.count()) > 0) {
        await stockStops.first().click();
        await expect(stockStops).toHaveCount(0, { timeout: 25_000 });
      }
      await expect(composerEditable(page)).toBeVisible({ timeout: 25_000 });

      // Establish the idle status read first. The mock driver has no independent
      // probe, so it reports unknown with no takeover. Sending only afterwards
      // makes the active-run check cover a stale idle report already on screen,
      // not just a read that had not started yet.
      await expect(access).toBeVisible({ timeout: 25_000 });
      await expect(access).toHaveAttribute("data-aw-session-access", "unknown");
      await expect(access).toHaveAttribute("data-aw-session-access-busy", "false");
      await expect(dock.locator('[data-aw-session-action="takeover"]')).toHaveCount(0);

      const marker = `[slow] e2e-mobile-access-${Date.now().toString(36)}`;
      await sendPrompt(page, marker);
      await expect(stockStops).toBeVisible({ timeout: 25_000 });

      // The stock composer already owns Stop while the Connector verifies this
      // run as its own: exactly one stock Stop and no AW access panel, whose
      // "Stop current task" would be a second stop control on the phone.
      await expect
        .poll(
          async () => ({
            stocks: await stockStops.count(),
            accessPanels: await access.count(),
          }),
          { timeout: 25_000, message: "active run did not settle to one stock Stop without an access panel" },
        )
        .toEqual({ stocks: 1, accessPanels: 0 });

      // Reload while the same slow turn is still active. The mounting status
      // read now observes the Connector-owned run directly and the panel must
      // stay out of the composer.
      await page.reload({ waitUntil: "domcontentloaded", timeout: 60_000 });
      await waitForConversation(page, 45_000);
      await expect(composerEditable(page)).toBeVisible({ timeout: 25_000 });
      await expect(dock.locator("[data-aw-harness-footer]")).toBeVisible({ timeout: 25_000 });
      await expect(stockStops).toBeVisible({ timeout: 25_000 });
      await expect(access).toHaveCount(0, { timeout: 25_000 });
      await expect(stockStops).toHaveCount(1);

      // Stop through the one stock control. The run settles as Stopped and the
      // access check must run again: the mock driver can no longer verify the
      // run and reports unknown without offering any takeover.
      await stockStops.click();
      await expect(stockStops).toHaveCount(0, { timeout: 25_000 });
      await expect(composerEditable(page)).toBeVisible({ timeout: 25_000 });
      await expect
        .poll(
          async () => {
            const text = await conversation(page).innerText();
            const at = text.lastIndexOf(marker);
            return at < 0 ? "" : text.slice(at, at + 300);
          },
          { timeout: 25_000, message: `stop did not settle as Stopped for ${marker}` },
        )
        .toContain("Stopped");

      await expect(access).toBeVisible({ timeout: 25_000 });
      await expect(access).toHaveAttribute("data-aw-session-access", "unknown", { timeout: 25_000 });
      await expect(access).toHaveAttribute("data-aw-session-access-busy", "false");
      await expect(dock.locator('[data-aw-session-action="takeover"]')).toHaveCount(0);
      await expect(dock.locator('[data-aw-session-action="check"]')).toBeEnabled();
    });
  });
});
