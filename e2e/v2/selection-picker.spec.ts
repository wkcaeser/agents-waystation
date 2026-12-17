import { expect, test } from "@playwright/test";
import { BASE_URL } from "./support/config";
import { chooseHarnessFromPicker, openSelectionPicker, selectionDialog } from "./support/helpers";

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

  test("refreshes an advertised text catalog without losing manual entry", async ({ page }) => {
    let catalogReady = false;
    await page.route("**/api/v1/hosts", async (route) => {
      const response = await route.fetch();
      if (!response.ok()) {
        await route.fulfill({ response });
        return;
      }
      const body = await response.json();
      for (const host of body.hosts ?? []) {
        for (const harness of host.harnesses ?? []) {
          if (!/Codex/i.test(harness.displayName || harness.kind)) continue;
          harness.catalog = {
            ...harness.catalog,
            fields: {
              ...harness.catalog?.fields,
              model: {
                type: "text",
                options: catalogReady ? [
                  { group: "OpenAI", value: "fixture-sol", label: "Sol" },
                  { value: "fixture-other", label: "Other · Other model" },
                  { value: "fixture-astra", label: "OpenAI · Astra" },
                ] : [],
              },
            },
          };
        }
      }
      await route.fulfill({ response, json: body });
    });

    await page.goto(`${BASE_URL}/`, { waitUntil: "domcontentloaded", timeout: 60_000 });
    await chooseHarnessFromPicker(page, /Codex/i);
    const dialog = selectionDialog(page);
    const manualInput = dialog.locator("[data-aw-picker-model-input]");
    await expect(manualInput).toBeVisible();
    await dialog.locator("[data-aw-picker-cancel]").click();
    await expect(dialog).toHaveCount(0);

    catalogReady = true;
    await openSelectionPicker(page);
    const modelField = dialog.locator('[data-aw-picker-field="model"]');
    await modelField.click();
    const provider = dialog.getByRole("group", { name: "OpenAI", exact: true });
    await expect(provider).toHaveCount(1);
    await expect(provider.getByRole("radio")).toHaveCount(2);

    await dialog.locator("[data-aw-picker-search]").fill("fixture-astra");
    const options = dialog.getByRole("radio");
    await expect(options).toHaveCount(1);
    await options.getByText("Astra").click();
    await expect(modelField).toContainText("Astra");

    await modelField.click();
    await dialog.locator("[data-aw-picker-manual-model]").click();
    await expect(manualInput).toBeFocused();
    await expect(manualInput).toHaveValue("fixture-astra");
    await manualInput.fill("private-model");
    await expect(modelField).toContainText("private-model");
  });
});
