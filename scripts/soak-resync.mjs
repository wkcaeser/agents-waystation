#!/usr/bin/env node
// Reconnect / resync soak for the v2 client.
//
//   node scripts/soak-resync.mjs
//   SOAK_ITERATIONS=10 node scripts/soak-resync.mjs    # shortened verification run
//
// Opens the mock-harness session in one Chromium context, sends [auto] prompts
// between offline/online toggles (context.setOffline) and checks after every
// reconnect that:
//   * the conversation is not permanently blank,
//   * every prompt/answer appears exactly once (no duplicate bubbles after
//     replay/resync),
//   * no unexpected page/console errors were raised,
//   * the composer is usable again (not stuck "connecting").
//
// Full run: 25 iterations (default). Writes e2e/artifacts/v2/soak.json.
// A connector restart variant is not automated here because scripts/e2e-stack.sh
// has no restart subcommand; the manual step is documented in e2e/README.md.
import { chromium, request } from "@playwright/test";
import { mkdirSync, readFileSync, writeFileSync } from "node:fs";
import { homedir } from "node:os";
import { join } from "node:path";

const DEFAULT_ITERATIONS = 25; // full soak; SOAK_ITERATIONS=10 for a quick verify
const iterations = Number.parseInt(process.env.SOAK_ITERATIONS ?? String(DEFAULT_ITERATIONS), 10);
if (!Number.isFinite(iterations) || iterations < 1) throw new Error("SOAK_ITERATIONS must be >= 1");

const base = process.env.AW_BASE ?? "http://127.0.0.1:18082";
const accountPath =
  process.env.AW_ACCOUNT ?? join(process.env.E2E_RUNTIME_DIR ?? "/tmp/waystation-e2e", "state/account.json");
const account = JSON.parse(readFileSync(accountPath, "utf8"));
const artifactDir = join(process.cwd(), "e2e", "artifacts", "v2");
mkdirSync(artifactDir, { recursive: true });

const BENIGN_CONSOLE = [
  /ERR_INTERNET_DISCONNECTED/i,
  /ERR_NETWORK_CHANGED/i,
  /ERR_CONNECTION_RESET/i,
  /Failed to load resource: net::ERR/i,
  /WebSocket is already in CLOSING or CLOSED state/i,
  /WebSocket connection to .* failed/i,
  /net::ERR_ABORTED/i,
];

const result = {
  base,
  startedAt: new Date().toISOString(),
  iterationsPlanned: iterations,
  iterationsCompleted: 0,
  offlineToggles: 0,
  messagesSent: 0,
  duplicateBubbles: [],
  blankDetected: [],
  stalledComposer: [],
  consoleErrors: [],
  ok: false,
};

const api = await request.newContext({ baseURL: base });
const login = await api.post("/api/v1/auth/login", {
  data: {
    email: account.email,
    password: account.password,
    deviceId: `soak-${Date.now().toString(36)}`,
    deviceName: "v2 soak",
    platform: "web",
  },
});
if (!login.ok()) {
  console.error(`soak: login failed HTTP ${login.status()}`);
  process.exit(1);
}
const storage = await api.storageState();
const sessions = (await (await api.get("/api/v1/sessions")).json()).sessions ?? [];
const mock = sessions.find((row) => row.harnessKind === "mock");
await api.dispose();
if (mock === undefined) {
  console.error("soak: no mock-harness session; start the stack with WAYSTATION_MOCK_HARNESS=1");
  process.exit(1);
}

const browser = await chromium.launch({ headless: true });
const context = await browser.newContext({ storageState: storage, viewport: { width: 1280, height: 900 } });
const page = await context.newPage();
page.on("pageerror", (error) => {
  const text = String(error).slice(0, 400);
  if (!BENIGN_CONSOLE.some((pattern) => pattern.test(text))) result.consoleErrors.push(`pageerror: ${text}`);
});
page.on("console", (message) => {
  if (message.type() !== "error") return;
  const text = message.text().slice(0, 400);
  if (!BENIGN_CONSOLE.some((pattern) => pattern.test(text))) result.consoleErrors.push(`console: ${text}`);
});

const conversation = () => page.locator('[data-slot="main.conversation"]');
const composer = () => page.locator('[data-composer-input]:visible').last();
const sendButton = () => page.locator('button[aria-label="Send message"]').first();

async function conversationText() {
  if ((await conversation().count()) === 0) return "";
  return conversation().innerText().catch(() => "");
}

async function waitForText(text, timeout = 30_000) {
  await page
    .waitForFunction(
      (needle) => {
        const root = document.querySelector('[data-slot="main.conversation"]') ?? document.body;
        return ((root && root.innerText) ?? "").includes(needle);
      },
      text,
      { timeout },
    )
    .catch(() => undefined);
  return (await conversationText()).includes(text);
}

async function sendPrompt(text) {
  const input = composer();
  await input.waitFor({ state: "visible", timeout: 30_000 });
  await input.click();
  await page.waitForTimeout(200);
  await page.keyboard.type(text, { delay: 10 });
  await page.waitForTimeout(200);
  const typed = (await input.textContent()) ?? "";
  if (!typed.includes(text)) throw new Error(`composer did not accept: ${text}`);
  await page.waitForFunction(
    () => {
      const button = document.querySelector('button[aria-label="Send message"]');
      return button !== null && !button.disabled;
    },
    undefined,
    { timeout: 15_000 },
  );
  await sendButton().click();
}

async function waitUsable(timeout = 30_000) {
  const deadline = Date.now() + timeout;
  while (Date.now() < deadline) {
    const input = composer();
    const visible = await input.isVisible().catch(() => false);
    const blank = (await conversationText()).length === 0;
    if (visible && !blank) return true;
    await page.waitForTimeout(500);
  }
  return false;
}

try {
  await page.goto(`${base}/s/${mock.id}`, { waitUntil: "domcontentloaded", timeout: 60_000 });
  await conversation().waitFor({ state: "visible", timeout: 45_000 });
  if (!(await waitUsable(45_000))) throw new Error("session did not become usable before soak");

  const bootstrap = `[auto] e2e-soak-bootstrap-${Date.now().toString(36)}`;
  await sendPrompt(bootstrap);
  if (!(await waitForText(`AUTO-OK ${bootstrap}`, 30_000))) throw new Error("bootstrap [auto] turn did not render");
  result.messagesSent += 1;

  for (let iteration = 1; iteration <= iterations; iteration += 1) {
    await context.setOffline(true);
    result.offlineToggles += 1;
    await page.waitForTimeout(300 + (iteration % 3) * 200);
    await context.setOffline(false);

    // Reconnect is asynchronous (WTP backoff); wait until the UI is usable
    // again, then prove liveness with a real round trip.
    if (!(await waitUsable(30_000))) {
      result.stalledComposer.push(iteration);
      throw new Error(`iteration ${iteration}: composer/conversation not usable after reconnect`);
    }
    const marker = `[auto] e2e-soak-${iteration}-${Date.now().toString(36)}`;
    await sendPrompt(marker);
    result.messagesSent += 1;
    if (!(await waitForText(`AUTO-OK ${marker}`, 45_000))) {
      throw new Error(`iteration ${iteration}: no ${marker} answer after reconnect`);
    }

    const text = await conversationText();
    if (text.length === 0) result.blankDetected.push(iteration);
    // Count user bubbles in the DOM: the mock answer embeds the prompt text
    // ("AUTO-OK <prompt>"), so a raw substring count would double-count it.
    const promptBubbles = await page.locator("[data-message-bubble]").filter({ hasText: marker }).count();
    if (promptBubbles !== 1) {
      result.duplicateBubbles.push({ iteration, needle: marker.slice(-28), occurrences: promptBubbles, kind: "user-bubble" });
    }
    const answerOccurrences = text.split(`AUTO-OK ${marker}`).length - 1;
    if (answerOccurrences !== 1) {
      result.duplicateBubbles.push({ iteration, needle: `AUTO-OK ${marker.slice(-20)}`, occurrences: answerOccurrences, kind: "answer-text" });
    }
    const bootstrapBubbles = await page.locator("[data-message-bubble]").filter({ hasText: bootstrap }).count();
    if (bootstrapBubbles !== 1) {
      result.duplicateBubbles.push({ iteration, needle: "bootstrap", occurrences: bootstrapBubbles, kind: "user-bubble" });
    }
    result.iterationsCompleted = iteration;
    if (iteration % 5 === 0) console.log(`soak: ${iteration}/${iterations} reconnects ok`);
  }

  result.ok =
    result.iterationsCompleted === iterations &&
    result.duplicateBubbles.length === 0 &&
    result.blankDetected.length === 0 &&
    result.stalledComposer.length === 0 &&
    result.consoleErrors.length === 0;
  if (result.ok) {
    await page.screenshot({ path: join(artifactDir, "soak-final.png") });
  }
} catch (error) {
  result.failure = String(error).slice(0, 2000);
  try {
    await page.screenshot({ path: join(artifactDir, "soak-failure.png") });
    result.failureBody = (await conversationText()).slice(-800);
  } catch {
    // best effort diagnostics
  }
} finally {
  result.finishedAt = new Date().toISOString();
  writeFileSync(join(artifactDir, "soak.json"), `${JSON.stringify(result, null, 2)}\n`);
  console.log(JSON.stringify(result, null, 1));
  await browser.close();
  process.exit(result.ok ? 0 : 1);
}
