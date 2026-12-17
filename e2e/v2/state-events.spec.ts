import { expect, test, type Page } from "@playwright/test";
import { BASE_URL } from "./support/config";
import {
  composer,
  conversation,
  fetchSessions,
  findMockSession,
  openSelectionPicker,
  sendButton,
  stopButton,
  waitForConversation,
} from "./support/helpers";

/**
 * Eventized non-timeline state:
 *  - a selection change on device A must reach device B through session_meta in
 *    the event stream (no REST catalog poll involved);
 *  - a host-queue mutation must reach the open session as a queue_state event and
 *    render in the stock QueueDock, then dispatch after the running turn stops.
 *
 * The suite's global teardown also audits the event log (queue_state/session_meta
 * must be ordered and the turn log must stay intact).
 */

async function readFaceModel(page: Page, sessionId: string): Promise<string> {
  return page.evaluate((sid) => {
    const ctx = (globalThis as Record<string, unknown>).__AW_CTX__ as
      | { get?: (key: string) => unknown }
      | undefined;
    const sessions = ctx?.get?.("sessions") as
      | { retain: (id: string, opts: { source: string }) => { binding: { session: { getSnapshot: () => { model: string } } } } }
      | undefined;
    if (sessions === undefined) throw new Error("bootAudit ctx missing");
    const ref = sessions.retain(sid, { source: "e2e-state-events" });
    return ref.binding.session.getSnapshot().model;
  }, sessionId);
}

async function sendSlow(page: Page, marker: string): Promise<void> {
  await composer(page).click();
  await page.waitForTimeout(120);
  await page.keyboard.type(marker, { delay: 6 });
  await page.waitForTimeout(120);
  await expect(sendButton(page)).toBeEnabled({ timeout: 15_000 });
  await sendButton(page).click();
  await expect(stopButton(page)).toBeVisible({ timeout: 25_000 });
}

test.describe("eventized state", () => {
  test("selection change reaches another device through session_meta", async ({ browser, request }) => {
    test.slow();
    const rows = await fetchSessions(request);
    const dsh = rows.find((row) => row.harnessKind === "dsh");
    if (dsh === undefined) throw new Error("no DSH session; dsh-write.spec.ts runs first in the suite and creates one");
    const contextA = await browser.newContext();
    const contextB = await browser.newContext();
    const pageA = await contextA.newPage();
    const pageB = await contextB.newPage();
    try {
      await pageA.goto(`${BASE_URL}/s/${dsh.id}`, { waitUntil: "domcontentloaded", timeout: 60_000 });
      await waitForConversation(pageA, 45_000);
      await pageB.goto(`${BASE_URL}/s/${dsh.id}?bootAudit=1`, { waitUntil: "domcontentloaded", timeout: 60_000 });
      await waitForConversation(pageB, 45_000);
      await pageB.waitForTimeout(2_000);
      const before = await readFaceModel(pageB, dsh.id);

      await expect(pageA.getByRole("button", { name: "Model and options" }).first()).toBeVisible({ timeout: 25_000 });
      const dialog = await openSelectionPicker(pageA);
      const modelField = dialog.locator('[data-aw-picker-field="model"]').first();
      await expect(modelField).toBeVisible({ timeout: 10_000 });
      await modelField.click();
      await expect(dialog).toHaveAttribute("data-aw-selection-view", "model");
      const modelOptions = dialog.locator("[data-aw-picker-option]");
      await expect(modelOptions.first()).toBeVisible({ timeout: 10_000 });
      const optionValues = await modelOptions.evaluateAll((els) =>
        els.map((el) => el.getAttribute("data-aw-picker-option") ?? ""),
      );
      const alternativeIndex = optionValues.findIndex((value) => value !== "" && value !== before);
      if (alternativeIndex < 0) throw new Error(`no alternative model in catalog: ${optionValues.join(",")}`);
      const alternative = optionValues[alternativeIndex]!;
      await modelOptions.nth(alternativeIndex).click();
      await expect(dialog).toHaveAttribute("data-aw-selection-view", "main");
      await dialog.getByRole("button", { name: "Apply" }).click();
      await expect(dialog).toBeHidden({ timeout: 10_000 });

      // Device B has no catalog polling loop; the model only changes via the
      // session_meta event in the shared event stream.
      await expect
        .poll(async () => readFaceModel(pageB, dsh.id), { timeout: 20_000, message: "device B did not apply the session_meta selection event" })
        .toBe(alternative);
    } finally {
      await contextA.close();
      await contextB.close();
    }
  });

  test("a queue mutation is eventized and renders in the stock queue dock", async ({ page, request }) => {
    test.slow();
    const rows = await fetchSessions(request);
    const mock = findMockSession(rows);
    if (mock === undefined) throw new Error("no mock-harness session in the REST catalog");
    const marker = `queue-event-${Date.now().toString(36)}`;

    await page.goto(`${BASE_URL}/s/${mock.id}`, { waitUntil: "domcontentloaded", timeout: 60_000 });
    await waitForConversation(page, 45_000);
    await expect(composer(page)).toBeVisible({ timeout: 45_000 });
    await sendSlow(page, `[slow] ${marker}-turn`);

    // [auto] keeps the dispatched mock turn on the deterministic immediate path
    // (a plain prompt would open an approval card and leave the composer busy for
    // the next spec).
    const enqueue = await request.post(`${BASE_URL}/api/v1/sessions/${mock.id}/queue`, {
      data: { clientItemId: marker, content: [{ type: "text", text: `[auto] ${marker}` }] },
    });
    expect(enqueue.status(), await enqueue.text()).toBe(201);

    // The queued item renders from the queue_state event folded into the view
    // model (the live visibility path is the event stream, not a REST fetch).
    await expect
      .poll(async () => (await conversation(page).innerText()).includes(marker), { timeout: 20_000, message: "queued item never rendered" })
      .toBe(true);

    await stopButton(page).click();
    // After the running turn stops the queue dispatches the item immediately, so
    // the composer may show Stop again for the dispatched turn; assert the
    // durable outcome instead of a transient button state.
    await expect
      .poll(async () => page.locator("[data-message-bubble]").filter({ hasText: marker }).count(), {
        timeout: 45_000,
        message: "dispatched queue item never became a user bubble",
      })
      .toBeGreaterThanOrEqual(1);
    await expect
      .poll(
        async () => {
          const queue = await request.get(`${BASE_URL}/api/v1/sessions/${mock.id}/queue`);
          const body = (await queue.json()) as { items?: Array<{ clientItemId: string }> };
          return (body.items ?? []).some((item) => item.clientItemId === marker);
        },
        { timeout: 30_000, message: "queued item was not dispatched after the turn stopped" },
      )
      .toBe(false);
    // Let the dispatched auto turn finish so the shared mock session is idle for
    // the next spec (stop-races) instead of leaving the composer in a run state.
    await expect(composer(page)).toBeVisible({ timeout: 45_000 });
  });
});
