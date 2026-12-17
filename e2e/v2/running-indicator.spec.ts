import { expect, test } from "@playwright/test";
import { conversation, fetchSessions, findMockSession, openMockSession, sendPrompt, stopButton } from "./support/helpers";

test.describe("running brand on mobile", () => {
  test.use({ viewport: { width: 390, height: 844 }, isMobile: true, hasTouch: true });

  test("uses the AW mark, including with reduced motion, and clears it after Stop", async ({ page, request }) => {
    const mock = findMockSession(await fetchSessions(request));
    if (mock === undefined) throw new Error("no mock-harness session in the REST catalog");
    await openMockSession(page, mock.id);
    await sendPrompt(page, `[slow] e2e-running-brand-${Date.now()}`);
    const running = conversation(page).locator("[data-chat-running]:not([data-holding])");
    const mark = running.locator("[data-aw-running-mark]");
    await expect(mark).toBeVisible();
    await expect(mark).toHaveText("AW");
    await expect(mark).toHaveAttribute("aria-hidden", "true");
    await expect(running.getByRole("status")).not.toBeEmpty();

    await page.emulateMedia({ reducedMotion: "reduce" });
    await expect(mark).toBeVisible();
    await expect(running.locator("[class*='runningWhale'], svg")).toHaveCount(0);
    await stopButton(page).click();
    await expect(running).toHaveCount(0);
  });
});
