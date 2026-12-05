import { mkdirSync, readFileSync, writeFileSync } from "node:fs";
import { join } from "node:path";
import { expect, type APIRequestContext, type Page } from "@playwright/test";
import { ACCOUNT_PATH, ARTIFACT_DIR, BASE_URL, type SessionRow } from "./config";

export interface QAAccount {
  base: string;
  email: string;
  password: string;
  userId: string;
}

export function readAccount(): QAAccount {
  const parsed = JSON.parse(readFileSync(ACCOUNT_PATH, "utf8")) as Partial<QAAccount>;
  if (!parsed.email || !parsed.password) throw new Error(`test account is missing email/password: ${ACCOUNT_PATH}`);
  return {
    base: parsed.base ?? BASE_URL,
    email: parsed.email,
    password: parsed.password,
    userId: parsed.userId ?? "",
  };
}

export function writeArtifact(name: string, value: unknown): string {
  mkdirSync(ARTIFACT_DIR, { recursive: true });
  const path = join(ARTIFACT_DIR, name);
  writeFileSync(path, `${JSON.stringify(value, null, 2)}\n`);
  return path;
}

/** Conversation root the stock UI renders once a session is bound. */
export function conversation(page: Page) {
  return page.locator('[data-slot="main.conversation"]');
}

export async function conversationText(page: Page): Promise<string> {
  const root = conversation(page);
  if ((await root.count()) === 0) return "";
  return root.innerText();
}

/** Wait until the conversation pane contains the given literal text. */
export async function waitForConversationText(page: Page, text: string, timeout = 30_000): Promise<void> {
  await page.waitForFunction(
    (needle) => {
      const root = document.querySelector('[data-slot="main.conversation"]') ?? document.body;
      return ((root as HTMLElement | null)?.innerText ?? "").includes(needle);
    },
    text,
    { timeout },
  );
}

export async function waitForConversation(page: Page, timeout = 30_000): Promise<void> {
  await conversation(page).waitFor({ state: "visible", timeout });
}

export function composer(page: Page) {
  return page.locator('[data-composer-input]:visible').last();
}

export function sendButton(page: Page) {
  return page.locator('button[aria-label="Send message"], button[aria-label="Steer message"], button[aria-label="Queue message"]').first();
}

export function stopButton(page: Page) {
  return page.locator('button[aria-label="Stop generating"]').first();
}

/** Type into the stock composer and submit. Mirrors e2e/stock-ui/v2-flow.mjs. */
export async function sendPrompt(page: Page, text: string): Promise<void> {
  const input = composer(page);
  await input.waitFor({ state: "visible", timeout: 30_000 });
  await input.click();
  await page.waitForTimeout(200);
  await page.keyboard.type(text, { delay: 10 });
  await page.waitForTimeout(200);
  const typed = (await input.textContent()) ?? "";
  expect(typed).toContain(text);
  await sendButton(page).waitFor({ state: "visible", timeout: 10_000 });
  await expect(sendButton(page)).toBeEnabled({ timeout: 10_000 });
  await sendButton(page).click();
}

/** Session rows from the REST catalog using the browser's cookie session. */
export async function fetchSessions(request: APIRequestContext): Promise<SessionRow[]> {
  const response = await request.get(`${BASE_URL}/api/v1/sessions`);
  expect(response.status()).toBe(200);
  const body = (await response.json()) as { sessions?: SessionRow[] };
  return body.sessions ?? [];
}

export function findMockSession(rows: readonly SessionRow[]): SessionRow | undefined {
  return rows.find((row) => row.harnessKind === "mock");
}

/** Count literal occurrences of a needle in a string. */
export function countOccurrences(haystack: string, needle: string): number {
  if (needle === "") return 0;
  return haystack.split(needle).length - 1;
}

/** Wait for the stock workspace/session tree to have at least one row. */
export function composerEditable(page: Page) {
  return page.locator('[data-composer-input][contenteditable="true"]').first();
}

/** Wait until the folded window has rendered at least one message/status row. */
export async function waitForSessionLoaded(page: Page, timeout = 45_000): Promise<void> {
  await expect
    .poll(async () => (await conversationText(page)).length > 0, { timeout, message: "stock session never rendered its folded window" })
    .toBe(true);
}

/** Open one REST catalog session in the stock shell and wait for its window. */
export async function openMockSession(page: Page, id: string): Promise<void> {
  await page.goto(`${BASE_URL}/s/${id}`, { waitUntil: "domcontentloaded", timeout: 60_000 });
  await waitForConversation(page, 45_000);
  await waitForSessionLoaded(page);
}

export async function waitForSessionTree(page: Page, timeout = 40_000): Promise<void> {
  await page
    .getByRole("tree", { name: "Sessions" })
    .getByRole("treeitem")
    .first()
    .waitFor({ state: "visible", timeout });
}

/** Wait for the shared v2 WebSocket to be online (header badge) if visible. */
export async function waitForRealtime(page: Page, timeout = 20_000): Promise<void> {
  await page
    .waitForFunction(
      () => {
        const text = document.body.innerText;
        return /online|已连接|connected/i.test(text) || document.querySelector('[data-slot="main.conversation"]') !== null;
      },
      undefined,
      { timeout },
    )
    .catch(() => undefined);
}
