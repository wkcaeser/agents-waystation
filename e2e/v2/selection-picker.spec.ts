import { expect, test } from "@playwright/test";
import { BASE_URL } from "./support/config";
import { openSelectionPicker, selectionDialog } from "./support/helpers";

/**
 * The model / Harness picker is an in-page sheet instead of native `<select>`
 * controls. On phones the native select UI filled the screen with an
 * unlabelled radio list and no visible way back, so this spec pins the sheet
 * behaviour: in-sheet Back, subpages, model search, Escape, and the system Back
 * gesture all dismiss or navigate without leaving the app.
 */
test.describe("selection sheet on mobile", () => {
  test.use({ viewport: { width: 390, height: 844 }, isMobile: true, hasTouch: true });

  test("uses an in-sheet picker with Back and never opens native selects", async ({ page }) => {
    await page.goto(`${BASE_URL}/`, { waitUntil: "domcontentloaded", timeout: 60_000 });
    const dialog = await openSelectionPicker(page);
    await expect(dialog.locator("select")).toHaveCount(0);
    await expect(dialog.locator("[data-aw-picker-back]")).toBeVisible();

    const harnessField = dialog.locator('[data-aw-picker-field="harness"]').first();
    await expect(harnessField).toBeVisible({ timeout: 15_000 });
    await harnessField.click();
    await expect(dialog).toHaveAttribute("data-aw-selection-view", "harness");
    await expect(dialog.locator("select")).toHaveCount(0);
    await expect(dialog.locator(".aw-picker-title")).toContainText(/Harness|模型/);
    await expect(dialog.locator("[data-aw-picker-back]")).toContainText(/Back|返回/);
    // Back returns from the Harness subpage to the main sheet.
    await dialog.locator("[data-aw-picker-back]").click();
    await expect(dialog).toHaveAttribute("data-aw-selection-view", "main");
    await expect(harnessField).toBeFocused();

    // Pick Codex, which publishes a model list rather than a free-text field.
    await harnessField.click();
    await expect(dialog).toHaveAttribute("data-aw-selection-view", "harness");
    const harnessOptions = dialog.locator("[data-aw-picker-option]");
    await expect(harnessOptions.first()).toBeVisible({ timeout: 15_000 });
    await harnessOptions.filter({ hasText: /Codex/i }).first().click();
    await expect(dialog).toHaveAttribute("data-aw-selection-view", "main");

    const modelField = dialog.locator('[data-aw-picker-field="model"]').first();
    await expect(modelField).toBeVisible({ timeout: 15_000 });
    await modelField.click();
    await expect(dialog).toHaveAttribute("data-aw-selection-view", "model");
    await expect(dialog.getByRole("button", { name: /Back|返回/ })).toBeVisible();
    await expect(dialog.locator(".aw-picker-title")).toContainText(/model|模型/i);
    const search = dialog.locator("[data-aw-picker-search]");
    await expect(search).toBeVisible();
    const modelOptions = dialog.locator("[data-aw-picker-option]");
    await expect(modelOptions.first()).toBeVisible({ timeout: 15_000 });
    const totalBefore = await modelOptions.count();
    expect(totalBefore).toBeGreaterThan(1);
    const firstOptionName = (await modelOptions.first().innerText()).split("\n")[0]!.trim();
    await search.fill(firstOptionName);
    await expect.poll(async () => modelOptions.count(), { message: "model search did not filter the list" }).toBeLessThan(totalBefore);
    const chosenName = (await modelOptions.first().innerText()).split("\n")[0]!.trim();
    await modelOptions.first().click();
    await expect(dialog).toHaveAttribute("data-aw-selection-view", "main");
    await expect(modelField).toContainText(chosenName);

    // Escape backs out of a subpage, then closes the sheet and restores focus.
    await modelField.click();
    await expect(dialog).toHaveAttribute("data-aw-selection-view", "model");
    await page.keyboard.press("Escape");
    await expect(dialog).toHaveAttribute("data-aw-selection-view", "main");
    await page.keyboard.press("Escape");
    await expect(selectionDialog(page)).toHaveCount(0);
    await expect(page.locator('[data-aw-selection="draft"]')).toBeFocused();

    // Browser / Android Back dismisses the sheet instead of leaving the page.
    const urlBefore = page.url();
    await openSelectionPicker(page);
    await expect(selectionDialog(page)).toBeVisible();
    await page.goBack();
    await expect(selectionDialog(page)).toHaveCount(0);
    expect(page.url()).toBe(urlBefore);
  });
});
