import { expect, test, type Page } from "@playwright/test";
import { BASE_URL } from "./support/config";
import { fetchSessions, sendPrompt, waitForSessionTree, writeArtifact } from "./support/helpers";

/**
 * New session through the stock UI.
 *
 * Two behaviours are covered:
 *  1. the draft composer's AW Harness picker is honoured by CreateSession
 *     (the draft target): selecting Mock creates the session on the Mock
 *     harness instead of the host's first create-capable harness;
 *  2. draft -> real keeps exactly one row (no draft ghost), using a Claude
 *     session whose title is the prompt so the sidebar row is unambiguous.
 */

async function openNewDraft(page: Page): Promise<void> {
  await page.goto(`${BASE_URL}/`, { waitUntil: "domcontentloaded", timeout: 60_000 });
  await waitForSessionTree(page, 60_000);
  const workspaceRow = page.getByRole("treeitem").filter({ hasText: /^work/ }).first();
  const newSession = page.getByRole("button", { name: /New session in work/ }).first();
  await expect(async () => {
    await workspaceRow.hover({ timeout: 5_000 });
    await newSession.click({ timeout: 3_000 });
  }).toPass({ timeout: 30_000 });
}

/** Choose one offered harness in the draft composer picker. */
async function selectHarness(page: Page, label: RegExp): Promise<string[]> {
  const harnessSelect = page.getByLabel("Harness").first();
  await expect(harnessSelect).toBeVisible({ timeout: 30_000 });
  const offered = await harnessSelect.locator("option").allInnerTexts();
  const option = offered.find((text) => label.test(text)) ?? "";
  expect(option, `harness ${label} missing from picker: ${offered.join(", ")}`).not.toBe("");
  const value = await harnessSelect.locator("option").evaluateAll((options, needle) => {
    const match = options.find((candidate) => (candidate.textContent ?? "").includes(needle));
    return match instanceof HTMLOptionElement ? match.value : "";
  }, option);
  expect(value).not.toBe("");
  await harnessSelect.selectOption(value);
  return offered;
}

test.describe("new session", () => {
  test("draft harness selection is carried into create_session (Mock)", async ({ page, request }) => {
    test.slow();
    const token = `E2E-HARNESS-${Date.now().toString(36).toUpperCase()}`;
    await openNewDraft(page);
    const offeredHarnesses = await selectHarness(page, /Mock/);

    const knownIds = new Set((await fetchSessions(request)).map((row) => row.id));
    await sendPrompt(page, token);
    let created = [] as Awaited<ReturnType<typeof fetchSessions>>;
    await expect
      .poll(
        async () => {
          created = (await fetchSessions(request)).filter((row) => !knownIds.has(row.id));
          return created.length;
        },
        { timeout: 120_000, message: `no new session became visible through REST after ${token}` },
      )
      .toBe(1);

    expect(created[0]!.harnessKind, "draft creation ignored the picker's Mock selection").toBe("mock");
    writeArtifact("new-session-harness.json", {
      sessionId: created[0]!.id,
      harnessKind: created[0]!.harnessKind,
      selectedHarness: "mock",
      offeredHarnesses,
      measuredAt: new Date().toISOString(),
    });
    // Do NOT archive this session: the mock harness keeps exactly one native
    // session, so the created one is the live "mock" session later specs use.
  });

  test("draft -> real keeps exactly one row", async ({ page, request }) => {
    test.slow();
    const token = `E2E-NEWSESSION-${Date.now().toString(36).toUpperCase()}`;
    await openNewDraft(page);
    await selectHarness(page, /Claude/i);

    // The stock draft's default permission mode (workspace-write) is rejected by
    // Claude; the stock dialog's Accept edits is accepted.
    await page.getByRole("button", { name: "Model and options" }).first().click();
    const dialog = page.getByRole("dialog").first();
    await expect(dialog).toBeVisible({ timeout: 10_000 });
    await dialog.locator("select").nth(1).selectOption("acceptEdits");
    await dialog.getByRole("button", { name: "Apply" }).click();
    await expect(dialog).toBeHidden({ timeout: 10_000 });

    await sendPrompt(page, token);
    let created = [] as Awaited<ReturnType<typeof fetchSessions>>;
    await expect
      .poll(
        async () => {
          created = (await fetchSessions(request)).filter((row) => row.title.includes(token));
          return created.length;
        },
        { timeout: 120_000, message: `session with title ${token} never became visible through REST` },
      )
      .toBe(1);

    // Exactly one sidebar row for the unique title, and exactly one REST row.
    await expect(page.locator('[data-slot="main.conversation"]')).toBeVisible({ timeout: 60_000 });
    await expect
      .poll(async () => page.getByRole("treeitem").filter({ hasText: token }).count(), { timeout: 60_000 })
      .toBe(1);
    expect((await fetchSessions(request)).filter((row) => row.title.includes(token))).toHaveLength(1);

    // Reload: still one row (a draft ghost would resurrect a second row).
    await page.reload({ waitUntil: "domcontentloaded", timeout: 60_000 });
    await waitForSessionTree(page, 60_000);
    await expect
      .poll(async () => page.getByRole("treeitem").filter({ hasText: token }).count(), { timeout: 60_000 })
      .toBe(1);
    const afterReload = (await fetchSessions(request)).filter((row) => row.title.includes(token));
    expect(afterReload).toHaveLength(1);
    expect(afterReload[0]!.id).toBe(created[0]!.id);

    writeArtifact("new-session.json", {
      sessionId: created[0]!.id,
      harnessKind: created[0]!.harnessKind,
      sidebarRowsAfterCreate: 1,
      restRowsAfterCreate: 1,
      sidebarRowsAfterReload: 1,
      restRowsAfterReload: 1,
      measuredAt: new Date().toISOString(),
    });
    await request.post(`${BASE_URL}/api/v1/sessions/${created[0]!.id}/archive`);
  });
});
