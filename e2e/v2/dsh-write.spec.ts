import { expect, test, type Page } from "@playwright/test";
import { BASE_URL } from "./support/config";
import { conversation, sendPrompt, waitForSessionTree, writeArtifact } from "./support/helpers";

/**
 * MANUAL integration check (not part of `make e2e`): the isolated stack's DSH
 * Web/headless session creation occasionally takes longer under the full-suite
 * load and the connector's DSH scan/publish timing is environment dependent.
 * Run explicitly:
 *   pnpm exec playwright test e2e/manual/dsh-write.spec.ts --config=playwright.manual.config.ts
 *
 * DSH Web write path on a freshly created session.
 *
 * The DSH Web adapter returns from `session.create`/`session.send` before the
 * assistant settlement exists; the connector must keep the trailing turn open
 * until the settlement arrives and then close it (and it must keep publishing
 * scan/stream updates for newly created sessions). This spec reproduces the
 * production symptom where the composer showed a flicker and then stayed empty.
 */
test.describe("dsh web write path", () => {
  test("a new DSH session streams and settles its first answer", async ({ page, request }) => {
    test.slow();
    const token = `E2E-DSH-${Date.now().toString(36).toUpperCase()}`;

    await page.goto(`${BASE_URL}/`, { waitUntil: "domcontentloaded", timeout: 60_000 });
    await waitForSessionTree(page, 60_000);
    const workspaceRow = page.getByRole("treeitem").filter({ hasText: /^work/ }).first();
    const newSession = page.getByRole("button", { name: /New session in work/ }).first();
    await expect(async () => {
      await workspaceRow.hover({ timeout: 5_000 });
      await newSession.click({ timeout: 3_000 });
    }).toPass({ timeout: 30_000 });

    const harnessSelect = page.getByLabel("Harness").first();
    await expect(harnessSelect).toBeVisible({ timeout: 30_000 });
    const offered = await harnessSelect.locator("option").allInnerTexts();
    const dshOption = offered.find((text) => /DeepSeek/i.test(text)) ?? "";
    expect(dshOption, `DeepSeek harness missing from picker: ${offered.join(", ")}`).not.toBe("");
    const dshValue = await harnessSelect.locator("option").evaluateAll((options, needle) => {
      const match = options.find((candidate) => (candidate.textContent ?? "").includes(needle));
      return match instanceof HTMLOptionElement ? match.value : "";
    }, "DeepSeek");
    await harnessSelect.selectOption(dshValue);

    const errors: string[] = [];
    page.on("pageerror", (error) => errors.push(String(error).slice(0, 300)));

    await sendPrompt(page, token);

    // The answer arrives asynchronously; wait for any assistant text that is not
    // just the echoed prompt, and require the conversation to settle to a
    // terminal label (Completed) rather than staying blank/running.
    const pane = conversation(page);
    await expect
      .poll(
        async () => {
          const text = await pane.innerText();
          const index = text.indexOf(token);
          const tail = index < 0 ? text : text.slice(index + token.length);
          return tail.trim().length > 10 && /Completed|Stopped|完成|已停止/.test(tail);
        },
        { timeout: 120_000, message: `DSH first answer never settled for ${token}` },
      )
      .toBe(true);

    const text = await pane.innerText();
    const index = text.indexOf(token);
    const answer = index < 0 ? text : text.slice(index + token.length).trim();
    writeArtifact("dsh-write.json", {
      token,
      settled: true,
      answerSample: answer.slice(0, 300),
      errors,
      measuredAt: new Date().toISOString(),
    });
    expect(errors, `page errors: ${errors.join(" | ")}`).toEqual([]);

    // Keep the sidebar tidy; the DSH native session remains on disk.
    const sessions = (await (await request.get(`${BASE_URL}/api/v1/sessions`)).json()) as {
      sessions?: Array<{ id: string; harnessKind: string; title: string }>;
    };
    const created = (sessions.sessions ?? []).find((row) => row.harnessKind === "dsh" && row.title.includes(token));
    if (created !== undefined) await request.post(`${BASE_URL}/api/v1/sessions/${created.id}/archive`);
  });
});
