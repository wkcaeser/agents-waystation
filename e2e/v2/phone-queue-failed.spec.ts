import { execFileSync } from "node:child_process";
import { expect, test, type Page } from "@playwright/test";
import { BASE_URL } from "./support/config";
import { fetchSessions, waitForConversation, writeArtifact } from "./support/helpers";

/**
 * Phone-width queue dock: a durable failed queue row must show its failure strip
 * and keep its retry/remove affordances reachable (the "failed row stuck in the
 * composer queue strip" report). The queue dock is the stock DSH composer dock;
 * AW only feeds it the inbox projection, so this verifies the user-facing path on
 * a 390x844 viewport.
 */
test.use({ viewport: { width: 390, height: 844 } });


function sql(query: string): string {
  const container = process.env.E2E_DB_CONTAINER ?? "waystation-postgres";
  return execFileSync(
    "sudo",
    ["-n", "docker", "exec", container, "psql", "-U", "waystation", "-d", "waystation_v1", "-tAc", query],
    { encoding: "utf8", timeout: 30_000 },
  ).trim();
}

function queueRows(sessionId: string): Array<{ id: string; state: string; attempts: number; error: string }> {
  const raw = sql(
    `SELECT coalesce(json_agg(json_build_object('id',id,'state',state,'attempts',dispatch_attempts,'error',coalesce(last_error->>'code',''))),'[]'::json) FROM session_queue WHERE session_id='${sessionId}'`,
  );
  return JSON.parse(raw) as Array<{ id: string; state: string; attempts: number; error: string }>;
}

async function settleSession(page: Page): Promise<void> {
  // Stop any running turn and reject pending approvals so the stock composer
  // (and therefore the queue dock) is on screen.
  for (let attempt = 0; attempt < 4; attempt += 1) {
    const stop = page.getByRole("button", { name: /Stop run|停止/ }).first();
    if ((await stop.count()) > 0 && (await stop.isVisible())) {
      await stop.click().catch(() => undefined);
      await page.waitForTimeout(800);
    }
    const reject = page.getByRole("button", { name: /Reject|拒绝/ }).first();
    if ((await reject.count()) > 0 && (await reject.isVisible())) {
      await reject.click().catch(() => undefined);
      await page.waitForTimeout(800);
    }
    const composer = page.locator("[data-composer-input]").first();
    if ((await composer.count()) > 0) {
      const visible = await composer.isVisible().catch(() => false);
      if (visible) return;
    }
    await page.waitForTimeout(500);
  }
}

async function expandDock(page: Page) {
  const dock = page.locator("[data-queue-dock]").first();
  await expect(dock).toBeVisible({ timeout: 30_000 });
  const header = dock.locator("button").first();
  if ((await header.getAttribute("aria-expanded")) === "false") await header.click();
  await expect(dock.locator("ul")).toBeVisible({ timeout: 10_000 });
}

function sqlAvailable(): boolean {
  try {
    sql("SELECT 1");
    return true;
  } catch {
    return false;
  }
}

test("failed queue rows stay retryable and removable at phone width", async ({ page, request }) => {
  test.slow();
  // Dev-only harness: it prepares rows with direct SQL against the isolated
  // stack database, so it skips when that database is not reachable.
  test.skip(!sqlAvailable(), "isolated stack database unavailable (dev-only harness)");
  // The mock harness keeps exactly one native session; the durable queue is
  // independent of it, so the strip can be exercised there.
  const catalog = await fetchSessions(request);
  const mock = catalog.find((row) => row.harnessKind === "mock");
  expect(mock, `no mock-harness session in the catalog: ${catalog.map((row) => row.harnessKind).join(",")}`).toBeTruthy();
  const sessionId = mock!.id;

  await page.goto(`${BASE_URL}/s/${sessionId}`, { waitUntil: "domcontentloaded", timeout: 60_000 });
  await waitForConversation(page, 45_000);
  await settleSession(page);

  // Start from an empty durable queue, then insert two failed rows directly (the
  // shape the server leaves after an unknown dispatch) so no approval can hide
  // the dock and no dispatcher can settle them under us.
  sql(`DELETE FROM session_queue WHERE session_id='${sessionId}'`);
  const stamp = Date.now().toString(36).toUpperCase();
  const insert = sql(
    `WITH s AS (SELECT user_id, host_id FROM agent_sessions WHERE id='${sessionId}')
     INSERT INTO session_queue (id,session_id,user_id,host_id,position,placement,state,content,client_item_id,revision,dispatch_attempts,last_error,created_at,updated_at)
     SELECT v.id,'${sessionId}',s.user_id,s.host_id,v.pos,'next-turn','failed',
            jsonb_build_array(jsonb_build_object('type','text','text',v.text)),v.cid,1,2,
            '{"code":"command_expired","message":"the command expired before the connector accepted it"}'::jsonb,now(),now()
     FROM s, (VALUES
       ('qe-phone-${stamp}-a','qa-phone-${stamp}-a','QA-COMP ${stamp} phone failed A',1),
       ('qe-phone-${stamp}-b','qa-phone-${stamp}-b','QA-COMP ${stamp} phone failed B',2)
     ) AS v(id,cid,text,pos)
     RETURNING id`,
  );
  const insertedIds = insert.split("\n").map((line) => line.trim()).filter((line) => line.startsWith("qe-phone-"));
  expect(insertedIds.length, "failed rows were not inserted").toBe(2);

  await page.reload({ waitUntil: "domcontentloaded", timeout: 60_000 });
  await waitForConversation(page, 45_000);
  await settleSession(page);
  await expandDock(page);

  const rows = page.locator("[data-queue-dock] li");
  expect(await rows.count(), "the failed queue rows are not rendered in the dock").toBeGreaterThanOrEqual(2);
  const statusText = await page.locator("[data-queue-dock] [role='status']").first().innerText();
  expect(statusText, "the failed row does not render its failure reason").toMatch(/发送失败|Failed/);
  expect(statusText).toMatch(/过期|expired/i);

  const retry = page.locator("[data-queue-dock] button[aria-label='重试'], [data-queue-dock] button[aria-label='Retry']").first();
  const remove = page.locator("[data-queue-dock] button[aria-label='删除排队消息'], [data-queue-dock] button[aria-label='Remove queued message']").first();
  await expect(retry, "retry affordance missing for a failed queue row").toBeVisible({ timeout: 10_000 });
  await expect(remove, "remove affordance missing for a failed queue row").toBeVisible({ timeout: 10_000 });

  const viewport = page.viewportSize()!;
  const actionBoxes: Record<string, { x: number; width: number; enabled: boolean }> = {};
  for (const [name, locator] of [
    ["retry", retry],
    ["remove", remove],
  ] as const) {
    const box = await locator.boundingBox();
    expect(box, `${name} has no layout box`).not.toBeNull();
    expect(box!.x, `${name} is left of the phone viewport`).toBeGreaterThanOrEqual(0);
    expect(box!.x + box!.width, `${name} overflows the phone viewport`).toBeLessThanOrEqual(viewport.width + 1);
    actionBoxes[name] = { x: box!.x, width: box!.width, enabled: await locator.isEnabled() };
    expect(actionBoxes[name]!.enabled, `${name} is disabled`).toBe(true);
  }
  await page.screenshot({ path: "test-results/phone-queue-failed-before.png", fullPage: false });

  const beforeRetryRow = queueRows(sessionId).find((row) => row.state === "failed");
  await retry.click();
  await expect
    .poll(() => queueRows(sessionId).filter((row) => row.state === "failed").length, {
      timeout: 20_000,
      message: "retry never moved the failed row out of the failed state",
    })
    .toBeLessThan(2);
  const afterRetry = queueRows(sessionId);

  // Remove the remaining failed row (durable delete + strip disappears).
  // The mock harness opens a mock approval for the retried prompt; settle it
  // first so the composer and queue dock are visible again.
  await settleSession(page);
  await expandDock(page);
  await page.waitForTimeout(800);
  const removeAgain = page.locator("[data-queue-dock] button[aria-label='删除排队消息'], [data-queue-dock] button[aria-label='Remove queued message']").first();
  if ((await removeAgain.count()) > 0 && (await removeAgain.isVisible()) && (await removeAgain.isEnabled())) {
    await removeAgain.click();
  }
  await expect
    .poll(() => queueRows(sessionId).filter((row) => row.state === "failed").length, {
      timeout: 20_000,
      message: "remove did not clear the failed queue row",
    })
    .toBe(0);
  const remaining = queueRows(sessionId);
  await page.waitForTimeout(800);
  await page.screenshot({ path: "test-results/phone-queue-failed-after.png", fullPage: false });

  writeArtifact("phone-queue-failed.json", {
    sessionId,
    viewport,
    insertedIds,
    statusText,
    actionBoxes,
    beforeRetryRow: beforeRetryRow ?? null,
    afterRetry,
    remaining,
    retryWorked: afterRetry.filter((row) => row.state === "failed").length < afterRetry.length,
    removeWorked: remaining.filter((row) => row.state === "failed").length === 0,
    measuredAt: new Date().toISOString(),
  });
});
