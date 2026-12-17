import { expect, test } from "@playwright/test";
import {
  composerEditable,
  conversation,
  fetchSessions,
  findMockSession,
  openMockSession,
  sendPrompt,
  stopButton,
  waitForConversationText,
} from "./support/helpers";

/**
 * Repeated stop races on the shared mock session.
 *
 * Regression for the "stop overtakes the send/reconcile publish" family:
 *  - the interrupt settle publish must be pinned to the trailing user turn even
 *    when the scan snapshot is stale (otherwise it closes the stopped turn as
 *    completed);
 *  - a materialization/backfill publish built from a stale snapshot must hold a
 *    recently active turn open instead of closing it before the settlement
 *    (otherwise later assistant items land after turn/end).
 *
 * The suite's global teardown also audits the resulting event log (no event
 * after its turn/end, turn/end only after the settlement, etc.).
 */
test.describe("stop races", () => {
  test("three consecutive stops all settle as Stopped", async ({ page, request }) => {
    test.slow();
    const rows = await fetchSessions(request);
    const mock = findMockSession(rows);
    if (mock === undefined) throw new Error("no mock-harness session in the REST catalog");
    await openMockSession(page, mock.id);
    const stamp = Date.now().toString(36);

    for (let index = 1; index <= 3; index += 1) {
      const marker = `[slow] e2e-stop-race-${stamp}-${index}`;
      await sendPrompt(page, marker);
      await expect(stopButton(page)).toBeVisible({ timeout: 25_000 });
      await stopButton(page).click();
      await expect(stopButton(page)).toHaveCount(0, { timeout: 25_000 });
      await expect(composerEditable(page)).toBeVisible({ timeout: 25_000 });
      await expect
        .poll(
          async () => {
            const text = await conversation(page).innerText();
            const at = text.lastIndexOf(marker);
            return at < 0 ? "" : text.slice(at, at + 300);
          },
          { timeout: 25_000, message: `stop ${index} did not settle as Stopped for ${marker}` },
        )
        .toContain("Stopped");
      await waitForConversationText(page, marker, 25_000);
    }
  });
});
