import { execFileSync } from "node:child_process";
import { expect, test, type Page } from "@playwright/test";
import { BASE_URL, SEED, seededAnswer, seededPrompt } from "./support/config";
import { conversation, countOccurrences, waitForConversation, waitForConversationText, writeArtifact } from "./support/helpers";

/**
 * Load-earlier walk measurement + client memory hygiene for a long session.
 *
 * - Load earlier must walk to the native start with no dead clicks (earlier
 *   region is unlimited by default, DSH-Web-like; no limitReached).
 * - The mapped event window must be released when the user switches away from an
 *   idle session (heap drops) and cold-opened again on return (heap grows back,
 *   transcript refetches).
 *
 * LOAD_EARLIER_HUGE=1 re-seeds the long session with 50 000 events first.
 */
const HUGE_TURNS = 8_334; // 8 334 * 6 = 50 004 events

async function openLong(page: Page, turns: number) {
  await page.goto(`${BASE_URL}/s/${SEED.longSessionId}`, { waitUntil: "domcontentloaded", timeout: 60_000 });
  await waitForConversation(page, 60_000);
  await waitForConversationText(page, seededAnswer(turns), 120_000);
}

const loadEarlier = (page: Page) =>
  page.getByRole("button", { name: /Load earlier|加载更早/ }).first();

async function promptTurns(page: Page): Promise<number[]> {
  const text = await conversation(page).innerText();
  return [...text.matchAll(/E2E-LONG prompt turn (\d+)/g)].map((match) => Number(match[1]));
}

async function heapBytes(page: Page): Promise<number> {
  const cdp = await page.context().newCDPSession(page);
  try {
    await cdp.send("HeapProfiler.collectGarbage");
    const usage = (await cdp.send("Runtime.getHeapUsage")) as { usedSize: number };
    return usage.usedSize;
  } finally {
    await cdp.detach().catch(() => undefined);
  }
}

function mib(bytes: number): number {
  return Number((bytes / (1024 * 1024)).toFixed(1));
}

test("Load earlier walks unlimited history and switching sessions frees the window", async ({ page }) => {
  test.slow();
  test.setTimeout(600_000);
  const huge = process.env.LOAD_EARLIER_HUGE === "1";
  const expectedTurns = huge ? HUGE_TURNS : SEED.longTurns;
  if (huge) {
    execFileSync(process.execPath, ["scripts/seed-v2-events.mjs", "--turns", String(HUGE_TURNS)], {
      cwd: process.cwd(),
      encoding: "utf8",
      timeout: 180_000,
    });
  }

  await openLong(page, expectedTurns);
  const heapFirstPaint = await heapBytes(page);
  const steps: Array<{ click: number; before: number; after: number; button: boolean; growth: number; waitedMs: number }> = [];
  let previous = (await promptTurns(page)).length;
  let deadClicks = 0;
  let clicks = 0;
  for (let click = 1; click <= 400; click += 1) {
    if ((await loadEarlier(page).count()) === 0) break;
    const startedAt = Date.now();
    await loadEarlier(page).evaluate((element) => (element as HTMLElement).click());
    let after = previous;
    const deadline = Date.now() + 30_000;
    while (Date.now() < deadline) {
      after = (await promptTurns(page)).length;
      if (after !== previous) break;
      if ((await loadEarlier(page).count()) === 0) break;
      await page.waitForTimeout(150);
    }
    const growth = after - previous;
    if (growth <= 0) deadClicks += 1;
    steps.push({ click, before: previous, after, button: (await loadEarlier(page).count()) > 0, growth, waitedMs: Date.now() - startedAt });
    previous = after;
    clicks = click;
    if (growth > 0) deadClicks = 0;
    if (deadClicks >= 2) break;
  }
  const fullText = await conversation(page).innerText();
  const reachedStart = new RegExp(`${seededPrompt(1).replace(/[.*+?^${}()|[\]\\]/g, "\\$&")}\\b`).test(fullText);
  const heapFullWalk = await heapBytes(page);
  await page.screenshot({ path: "test-results/load-earlier-unlimited-full.png", fullPage: false });

  // Switch away in-app (conversation unmounts => unretained => mapped window
  // released). The 3-turn seeded session is the switch target.
  const shortRow = page.getByRole("treeitem").filter({ hasText: "E2E short history" }).first();
  await shortRow.click();
  await page.waitForFunction(
    () => (document.querySelector('[data-slot="main.conversation"]') as HTMLElement | null)?.innerText.includes("E2E-LONG answer turn 3") ?? false,
    undefined,
    { timeout: 30_000 },
  ).catch(() => undefined);
  await page.waitForTimeout(1_500);
  const heapAway = await heapBytes(page);
  await page.screenshot({ path: "test-results/load-earlier-after-switch-away.png", fullPage: false });

  // Return: the session cold-opens/refetches and renders the newest window.
  const longRow = page.getByRole("treeitem").filter({ hasText: "E2E long history" }).first();
  await longRow.click();
  await waitForConversation(page, 60_000);
  await waitForConversationText(page, seededAnswer(expectedTurns), 90_000);
  await page.waitForTimeout(1_000);
  const heapBack = await heapBytes(page);
  const backText = await conversation(page).innerText();
  const refetched = countOccurrences(backText, seededAnswer(expectedTurns)) > 0;
  await page.screenshot({ path: "test-results/load-earlier-after-return.png", fullPage: false });

  const result = {
    mode: huge ? "huge-50k" : "long-10k",
    events: expectedTurns * 6,
    clicks,
    deadClicks,
    reachedStart,
    heapFirstPaintMiB: mib(heapFirstPaint),
    heapFullWalkMiB: mib(heapFullWalk),
    heapAwayMiB: mib(heapAway),
    heapBackMiB: mib(heapBack),
    freedOnSwitchAwayMiB: mib(Math.max(0, heapFullWalk - heapAway)),
    refetchedOnReturn: refetched,
    steps,
    measuredAt: new Date().toISOString(),
  };
  const artifact = writeArtifact("load-earlier-unlimited.json", result);
  console.log(
    `[unlimited] clicks=${clicks} dead=${deadClicks} start=${reachedStart} heap first/full/away/back=` +
      `${result.heapFirstPaintMiB}/${result.heapFullWalkMiB}/${result.heapAwayMiB}/${result.heapBackMiB} MiB -> ${artifact}`,
  );

  expect(deadClicks, `Load earlier dead-ended: ${JSON.stringify(steps.slice(-3))}`).toBe(0);
  expect(reachedStart, "did not reach the native start").toBe(true);
  expect(refetched, "returning to the session did not refetch the newest window").toBe(true);
  expect(heapAway, "switching away did not free the retained window").toBeLessThan(heapFullWalk);
});
