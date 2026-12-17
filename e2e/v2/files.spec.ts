import { mkdirSync, rmSync, writeFileSync } from "node:fs";
import { join } from "node:path";
import { expect, test } from "@playwright/test";
import { BASE_URL } from "./support/config";

const DIR = "/tmp/waystation-e2e/work/e2e-download";
const NAME = `roundtrip-${Date.now().toString(36)}.txt`;
const BODY = "waystation host file download\n";

test("host file download streams through the authenticated connector", async ({ request }) => {
  mkdirSync(DIR, { recursive: true });
  const path = join(DIR, NAME);
  writeFileSync(path, BODY);
  try {
    const response = await request.get(`${BASE_URL}/api/file?path=${encodeURIComponent(path)}`);
    expect(response.status(), await response.text()).toBe(200);
    expect(await response.text()).toBe(BODY);
    expect(response.headers()["content-disposition"]).toContain(NAME);
  } finally {
    rmSync(path, { force: true });
  }
});

test("host file download rejects paths outside connector roots", async ({ request }) => {
  const response = await request.get(`${BASE_URL}/api/file?path=${encodeURIComponent("/etc/hostname")}`);
  expect([403, 404, 502]).toContain(response.status());
});
