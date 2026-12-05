import { execFileSync } from "node:child_process";
import { expect, test } from "@playwright/test";
import { BASE_URL } from "./support/config";
import { conversation, waitForConversation, waitForConversationText, writeArtifact } from "./support/helpers";

/**
 * History images must load through the v2 attachment bridge.
 *
 * The spec uploads a real 1x1 PNG through the normal REST asset route, seeds a
 * two-turn session whose assistant/user messages reference that asset id, then
 * opens the session and proves the fused client resolves the bytes through
 * `SessionFace.readAttachment` (the DSH attachment surface) instead of showing
 * a text label or a broken/404 image.
 */
const IMAGE_SESSION = "e2e-v2-image-0001";

// 1x1 transparent PNG.
const PNG_BASE64 =
  "iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAQAAAC1HAwCAAAAC0lEQVR42mNk+A8AAQUBAScY42YAAAAASUVORK5CYII=";

test.describe("image attachments", () => {
  let assetId = "";

  test.beforeAll(async ({ request }) => {
    const upload = await request.post(`${BASE_URL}/api/v1/assets`, {
      multipart: {
        file: {
          name: "e2e-shot.png",
          mimeType: "image/png",
          buffer: Buffer.from(PNG_BASE64, "base64"),
        },
      },
    });
    expect(upload.ok(), `asset upload failed: HTTP ${upload.status()}`).toBeTruthy();
    const body = (await upload.json()) as { id?: string };
    expect(body.id, "asset upload did not return an id").toBeTruthy();
    assetId = body.id as string;

    const output = execFileSync(
      process.execPath,
      ["scripts/seed-v2-events.mjs", "--image-only", "--image-asset", assetId],
      { cwd: process.cwd(), encoding: "utf8", timeout: 120_000 },
    );
    const summary = JSON.parse(output.trim().split("\n").at(-1) ?? "{}") as {
      imageSession?: { id?: string; events?: number };
    };
    expect(summary.imageSession?.events, `image seed failed: ${output.slice(0, 500)}`).toBeGreaterThan(0);
  });

  test("renders historical user and assistant images, with no 4xx asset reads", async ({ page }) => {
    const assetResponses: Array<{ url: string; status: number }> = [];
    const failures: string[] = [];
    page.on("response", (response) => {
      const url = response.url();
      if (!url.includes("/api/v1/assets/")) return;
      assetResponses.push({ url, status: response.status() });
      if (response.status() >= 400) failures.push(`HTTP ${response.status()} ${url}`);
    });
    page.on("pageerror", (error) => failures.push(`pageerror: ${String(error).slice(0, 300)}`));

    await page.goto(`${BASE_URL}/s/${IMAGE_SESSION}`, { waitUntil: "domcontentloaded", timeout: 60_000 });
    await waitForConversation(page, 45_000);
    await waitForConversationText(page, "E2E-IMAGE answer two", 45_000);
    await waitForConversationText(page, "E2E-IMAGE prompt one", 45_000);

    const scope = conversation(page);
    // Both the assistant image (turn 1) and the user image (turn 2) map to the
    // DSH image block, so two <img> elements are expected once loaded.
    await expect
      .poll(async () => scope.locator("img").count(), { timeout: 20_000 })
      .toBeGreaterThanOrEqual(2);

    // Loaded means the bytes came back through readAttachment, not just an
    // empty src placeholder.
    await expect
      .poll(
        async () => scope.locator("img").evaluateAll((images) => images.filter((image) => image.naturalWidth > 0).length),
        { timeout: 20_000 },
      )
      .toBeGreaterThanOrEqual(2);

    const artifact = writeArtifact("image-attachments.json", {
      sessionId: IMAGE_SESSION,
      assetId,
      assetResponses,
      failures,
    });
    expect(failures, `asset/console failures (${artifact})`).toEqual([]);
  });
});
