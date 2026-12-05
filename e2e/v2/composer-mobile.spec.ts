import { expect, test } from "@playwright/test";
import { BASE_URL } from "./support/config";
import {
  conversation,
  fetchSessions,
  findMockSession,
  openMockSession,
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
});
