import { defineConfig } from "@playwright/test";
import { BASE_URL, STORAGE_STATE } from "./e2e/v2/support/config";

// V2 conversation-event integration test suite. Discipline encoded here, not in prose:
// - workers=1, retries=0, headless: one Chromium at a time on the 2 vCPU host.
// - no test.skip/fixme; the skipped-reporter fails the run if any test skips.
// - traces are capped at 5 by the same reporter (test artifacts stay small).
// - global setup logs in through REST (test account), writes the storageState and
//   seeds the deterministic v2 sessions; the isolated stack itself is owned by
//   scripts/e2e-stack.sh and is only ever read.
export default defineConfig({
  testDir: "./e2e/v2",
  timeout: 240_000,
  expect: { timeout: 20_000 },
  fullyParallel: false,
  workers: 1,
  retries: 0,
  forbidOnly: true,
  reporter: [
    ["list"],
    ["json", { outputFile: "test-results/results.json" }],
    ["./e2e/reporters/skipped-reporter.ts"],
  ],
  use: {
    baseURL: BASE_URL,
    headless: true,
    viewport: { width: 1280, height: 900 },
    actionTimeout: 20_000,
    navigationTimeout: 60_000,
    screenshot: "only-on-failure",
    trace: "retain-on-failure",
    video: "off",
    serviceWorkers: "block",
    storageState: STORAGE_STATE,
  },
  globalSetup: "./e2e/v2/global-setup.ts",
  globalTeardown: "./e2e/v2/global-teardown.ts",
  outputDir: "test-results",
});
