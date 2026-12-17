import { expect, test, type BrowserContext, type Page } from "@playwright/test";
import { BASE_URL, STORAGE_STATE } from "./support/config";
import {
  countOccurrences,
  fetchSessions,
  findMockSession,
  sendPrompt,
  waitForConversation,
  waitForConversationText,
} from "./support/helpers";

/**
 * Two viewer devices (separate browser contexts, same account + session):
 * A opens and scrolls, B sends; both must render the new turn exactly once in
 * seq order and A's scroll position must stay where the user left it (no jump
 * to top / blank).
 */
test.describe("multi-device", () => {
  let sessionId = "";

  test.beforeAll(async ({ request }) => {
    const rows = await fetchSessions(request);
    const mock = findMockSession(rows);
    if (mock === undefined) throw new Error("no mock-harness session in the REST catalog");
    sessionId = mock.id;
  });

  test("a viewer stays anchored when another device sends", async ({ browser }) => {
    test.slow();
    const { contextA, contextB, pageA, pageB } = await openTwoDevices(browser, sessionId);
    try {
      const stamp = Date.now().toString(36);
      const prompt = `[auto] e2e-multi-${stamp}`;
      const answer = `AUTO-OK [auto] e2e-multi-${stamp}`;

      // Fill the live session first (the mock session's first paint can be
      // shorter than one viewport), then A is the passive scroller: move away
      // from the tail before B sends the measured turn.
      for (let fill = 0; fill < 6; fill += 1) {
        const fillPrompt = `[auto] e2e-multi-fill-${stamp}-${fill}`;
        await sendPrompt(pageB, fillPrompt);
        await waitForConversationText(pageB, `AUTO-OK ${fillPrompt}`, 30_000);
      }
      await waitForConversationText(pageA, `AUTO-OK [auto] e2e-multi-fill-${stamp}-5`, 45_000);

      const scroller = pageA.locator("[data-conversation-scroll]").first();
      await scroller.waitFor({ state: "visible", timeout: 20_000 });
      // The mock history also has older turns; pull one page so A has a real
      // scroll range to anchor in.
      const loadEarlier = pageA.getByRole("button", { name: "Load earlier" }).first();
      for (let extra = 0; extra < 2 && (await loadEarlier.count()) > 0; extra += 1) {
        await loadEarlier.click();
        await pageA.waitForTimeout(1500);
      }
      const before = await scroller.evaluate((element) => {
        const node = element as HTMLElement;
        node.scrollTop = Math.max(0, Math.floor((node.scrollHeight - node.clientHeight) / 2));
        return { top: node.scrollTop, height: node.scrollHeight, text: node.innerText.length };
      });
      await pageA.waitForTimeout(500);
      const moved = await scroller.evaluate((element) => (element as HTMLElement).scrollTop);
      expect(moved, `A could not scroll (height=${before.height}, viewport too tall?)`).toBeGreaterThan(0);

      await sendPrompt(pageB, prompt);
      await waitForConversationText(pageB, answer, 30_000);
      await waitForConversationText(pageA, answer, 45_000);

      for (const [name, page] of [
        ["A", pageA],
        ["B", pageB],
      ] as const) {
        const text = await page.locator('[data-slot="main.conversation"]').innerText();
        // The mock answer embeds the prompt text ("AUTO-OK <prompt>"), so count
        // the user bubble by DOM, not by substring.
        await expect(
          page.locator("[data-message-bubble]").filter({ hasText: prompt }),
          `device ${name}: expected exactly one prompt bubble`,
        ).toHaveCount(1);
        expect(countOccurrences(text, answer), `device ${name}: answer count`).toBe(1);
        expect(text.indexOf(prompt), `device ${name}: prompt before answer (seq order)`).toBeLessThan(text.indexOf(answer));
      }

      // A must not have jumped to the top or gone blank: the scroll offset stays
      // near where the user left it, and the earlier content is still there.
      const after = await scroller.evaluate((element) => {
        const node = element as HTMLElement;
        return { top: node.scrollTop, height: node.scrollHeight, text: node.innerText.length };
      });
      expect(after.top, `A jumped to the top (before=${moved}, after=${after.top})`).toBeGreaterThan(0);
      expect(Math.abs(after.top - moved), `A scroll offset jumped (before=${moved}, after=${after.top})`).toBeLessThan(250);
      expect(after.text).toBeGreaterThan(before.text - 200);
      expect(after.height).toBeGreaterThanOrEqual(before.height);
      await expect(pageA.locator('[data-slot="main.conversation"]')).toBeVisible();
    } finally {
      await contextB.close();
      await contextA.close();
    }
  });
});

async function openTwoDevices(
  browser: import("@playwright/test").Browser,
  sessionId: string,
): Promise<{ contextA: BrowserContext; contextB: BrowserContext; pageA: Page; pageB: Page }> {
  const contextA = await browser.newContext({ storageState: STORAGE_STATE, viewport: { width: 1280, height: 900 } });
  const contextB = await browser.newContext({ storageState: STORAGE_STATE, viewport: { width: 1280, height: 900 } });
  const pageA = await contextA.newPage();
  const pageB = await contextB.newPage();
  for (const page of [pageA, pageB]) {
    await page.goto(`${BASE_URL}/s/${sessionId}`, { waitUntil: "domcontentloaded", timeout: 60_000 });
    await waitForConversation(page, 45_000);
    await page
      .waitForFunction(
        () => (document.querySelector('[data-slot="main.conversation"]')?.innerText ?? "").length > 20,
        undefined,
        { timeout: 45_000 },
      )
      .catch(() => undefined);
  }
  return { contextA, contextB, pageA, pageB };
}
