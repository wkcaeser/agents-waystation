import { expect, test } from "@playwright/test";
import { BASE_URL } from "./support/config";
import { fetchSessions, findMockSession, openMockSession } from "./support/helpers";

/**
 * Open-source onboarding: a logged-in user must be able to mint a Connector
 * pairing code from the UI (the portal previously pointed at a non-existent
 * button), and the code must be accepted by the pairing endpoint.
 */
test.describe("connect a machine", () => {
  test("hosts panel mints a usable pairing code", async ({ page }) => {
    const rows = await fetchSessions(page.request);
    const mock = findMockSession(rows);
    if (mock === undefined) throw new Error("no mock-harness session in the REST catalog");
    await openMockSession(page, mock.id);

    const connect = page.locator("[data-aw-connect-host]").first();
    await expect(connect).toBeVisible({ timeout: 20_000 });
    await connect.click();

    const dialog = page.getByRole("dialog", { name: "Connect a machine" });
    await expect(dialog).toBeVisible({ timeout: 15_000 });
    const unixCommand = await dialog.locator("pre").innerText();
    expect(unixCommand).toContain("install-connector.sh");
    const match = /--pair-code\s+([A-Za-z0-9_-]+)/.exec(unixCommand);
    expect(match, `pairing command did not contain a code: ${unixCommand}`).not.toBeNull();
    await expect(dialog).toContainText(BASE_URL);

    // Platform tabs: Windows users get the PowerShell installer instead of a
    // raw `waystation-connector` command that is not installed yet.
    await dialog.getByRole("button", { name: "Windows" }).click();
    const windowsCommand = await dialog.locator("pre").innerText();
    expect(windowsCommand).toContain("install-connector.ps1");
    expect(windowsCommand).toContain("-PairCode");
    await dialog.getByRole("button", { name: "Linux / macOS" }).click();
    expect(await dialog.locator("pre").innerText()).toBe(unixCommand);

    const paired = await page.evaluate(async (code) => {
      const response = await fetch("/api/v1/connectors/pair", {
        method: "POST",
        credentials: "include",
        headers: { "Content-Type": "application/json" },
        body: JSON.stringify({
          code,
          deviceId: `e2e-pair-${Date.now().toString(36)}`,
          deviceName: "e2e-pair-host",
          hostname: "e2e-pair-host",
          platform: "linux",
          version: "e2e",
          hostKind: "server",
        }),
      });
      return response.status;
    }, match![1]);
    expect(paired, "pairing endpoint rejected the UI-generated code").toBe(200);
  });
});
