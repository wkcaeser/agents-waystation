import { expect, test, type ConsoleMessage, type Page } from "@playwright/test";
import { BASE_URL } from "./support/config";
import {
  conversation,
  countOccurrences,
  fetchSessions,
  findMockSession,
  sendButton,
  sendPrompt,
  stopButton,
  waitForConversation,
  waitForConversationText,
} from "./support/helpers";

/**
 * v2 write-path flow, ported from e2e/stock-ui/v2-flow.mjs into Playwright:
 * open the mock-harness session, send an [auto] prompt, decide a mock approval
 * (Allow once -> card gone -> run continues), then stop a [slow] turn and check
 * it renders as Stopped. No page/console errors are tolerated.
 */
test.describe("v2 conversation flow", () => {
  let sessionId = "";

  test.beforeAll(async ({ request }) => {
    const rows = await fetchSessions(request);
    const mock = findMockSession(rows);
    if (mock === undefined) throw new Error("no mock-harness session in the REST catalog (connector up with mock harness?)");
    sessionId = mock.id;
  });

  test("send, approve Allow once, stop a slow turn", async ({ page }) => {
    const errors: string[] = [];
    page.on("pageerror", (error) => errors.push(`pageerror: ${String(error).slice(0, 300)}`));
    page.on("console", (message: ConsoleMessage) => {
      if (message.type() === "error") errors.push(`console: ${message.text().slice(0, 300)}`);
    });

    await openMockSession(page, sessionId);
    const stamp = Date.now().toString(36);

    await sendPrompt(page, `[auto] e2e-flow-${stamp}`);
    await waitForConversationText(page, `AUTO-OK [auto] e2e-flow-${stamp}`, 30_000);

    await sendPrompt(page, `approval e2e-flow-${stamp}`);
    await expect(page.getByText("Allow once").first()).toBeVisible({ timeout: 25_000 });
    await page.getByRole("button", { name: /Allow once/i }).first().click();
    await expect
      .poll(async () => page.locator("[data-approval-key]").count(), { timeout: 25_000 })
      .toBe(0);
    await waitForConversationText(page, "Mock run", 25_000);

    await sendPrompt(page, `[slow] e2e-flow-${stamp}`);
    await expect(stopButton(page)).toBeVisible({ timeout: 25_000 });
    await stopButton(page).click();
    await expect(stopButton(page)).toHaveCount(0, { timeout: 25_000 });
    await expect(composerEditable(page)).toBeVisible({ timeout: 25_000 });
    // Scope the terminal label to THIS [slow] turn: the window can still show
    // "Stopped" from an older turn of the shared mock session, which used to
    // turn a "Completed" stop into a false green.
    await expect
      .poll(
        async () => {
          const text = await conversation(page).innerText();
          const index = text.lastIndexOf(`[slow] e2e-flow-${stamp}`);
          return index < 0 ? "" : text.slice(index, index + 400);
        },
        { timeout: 25_000, message: `stop did not settle to Stopped for e2e-flow-${stamp}` },
      )
      .toContain("Stopped");

    const text = await conversation(page).innerText();
    // The prompt text is a substring of the mock answer ("AUTO-OK <prompt>"),
    // so count user bubbles by DOM and answer/slow text by literal occurrence.
    await expect(page.locator("[data-message-bubble]").filter({ hasText: `[auto] e2e-flow-${stamp}` })).toHaveCount(1);
    await expect(page.locator("[data-message-bubble]").filter({ hasText: `[slow] e2e-flow-${stamp}` })).toHaveCount(1);
    expect(countOccurrences(text, `AUTO-OK [auto] e2e-flow-${stamp}`)).toBe(1);
    expect(countOccurrences(text, `[slow] e2e-flow-${stamp}`)).toBe(1);
    expect(errors, `page/console errors: ${errors.join(" | ")}`).toEqual([]);
  });
});

async function openMockSession(page: Page, id: string): Promise<void> {
  await page.goto(`${BASE_URL}/s/${id}`, { waitUntil: "domcontentloaded", timeout: 60_000 });
  await waitForConversation(page, 45_000);
  await waitForSessionLoaded(page);
}

function composerEditable(page: Page) {
  return page.locator('[data-composer-input][contenteditable="true"]').first();
}

/**
 * The stock shell hydrates in stages: the conversation pane exists before the
 * v2 snapshot has been folded into the chat. Wait for at least one rendered
 * chat turn so the first send cannot race the binding.
 */
async function waitForSessionLoaded(page: Page): Promise<void> {
  await page
    .waitForFunction(
      () => {
        const root = document.querySelector('[data-slot="main.conversation"]');
        return root !== null && (root.querySelector("[data-chat-flow]") !== null || (root.textContent ?? "").length > 20);
      },
      undefined,
      { timeout: 45_000 },
    )
    .catch(() => undefined);
  // The send button is disabled while the composer is empty (stock behaviour);
  // wait for the composer itself instead.
  await expect(composerEditable(page)).toBeVisible({ timeout: 20_000 });
}
