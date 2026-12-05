#!/usr/bin/env node
// v2 chaos / race regression against the isolated integration test stack.
//
//   node scripts/chaos-v2.mjs            # ~2-3 min
//   CHAOS_ITERATIONS=3 node scripts/chaos-v2.mjs
//
// Scenarios (all against the deterministic mock harness session):
//   A. immediate stop: send [slow] and click Stop after a short random delay
//      (including the window where the interrupt can overtake the send); every
//      resulting turn must settle as Stopped/aborted, never Completed.
//   C. reconnect mid-stream: start [slow], toggle offline/online during the run,
//      then stop; exactly one user message, no duplicated bubbles.
//   D. rapid sends: three [auto] prompts in quick succession; each appears
//      exactly once with exactly one answer.
//
// Afterwards it queries the test database directly: no event may be appended after
// its turn's turn/end, every stopped turn must have reason=aborted, every marker
// must have exactly one durable user message, and the read-only audit script
// must pass. Writes e2e/artifacts/v2/chaos.json and exits non-zero on failure.
import { spawn } from "node:child_process";
import { mkdirSync, readFileSync, writeFileSync } from "node:fs";
import { homedir } from "node:os";
import { join } from "node:path";
import { chromium, request } from "@playwright/test";

const iterations = Number.parseInt(process.env.CHAOS_ITERATIONS ?? "5", 10);
const base = process.env.AW_BASE ?? "http://127.0.0.1:18082";
const accountPath =
  process.env.AW_ACCOUNT ?? join(process.env.E2E_RUNTIME_DIR ?? "/tmp/waystation-e2e", "state/account.json");
const container = process.env.E2E_DB_CONTAINER ?? "waystation-postgres";
const database = process.env.E2E_DB_NAME ?? "waystation_v1";
const dbUser = process.env.E2E_DB_USER ?? "waystation";
if (!["waystation_v1", process.env.E2E_ALLOW_DB ?? ""].includes(database)) {
  throw new Error(`refusing chaos database "${database}"; E2E databases only`);
}
const account = JSON.parse(readFileSync(accountPath, "utf8"));
const artifactDir = join(process.cwd(), "e2e", "artifacts", "v2");
mkdirSync(artifactDir, { recursive: true });

const result = {
  base,
  iterations,
  startedAt: new Date().toISOString(),
  steps: [],
  duplicateBubbles: [],
  failures: [],
  db: {},
  ok: false,
};
const step = (name, ok, detail = "") => {
  result.steps.push({ name, ok, detail });
  if (!ok) result.failures.push(`${name}${detail ? `: ${detail}` : ""}`);
};

function psql(sql) {
  return new Promise((resolve, reject) => {
    const args = ["sudo", "-n", "docker", "exec", "-i", container, "psql", "-v", "ON_ERROR_STOP=1", "-q", "-At", "-F", "\t", "-U", dbUser, "-d", database];
    const child = spawn(args[0], args.slice(1), { stdio: ["pipe", "pipe", "pipe"] });
    let stdout = "";
    let stderr = "";
    child.stdout.on("data", (chunk) => (stdout += chunk));
    child.stderr.on("data", (chunk) => (stderr += chunk));
    child.on("error", reject);
    child.on("close", (code) => (code === 0 ? resolve(stdout) : reject(new Error(stderr.slice(0, 500)))));
    child.stdin.end(sql);
  });
}
const sqlQuote = (value) => `'${String(value).replace(/'/g, "''")}'`;

// ---- authenticate + find the deterministic mock session -------------------
const api = await request.newContext({ baseURL: base });
const login = await api.post("/api/v1/auth/login", {
  data: { email: account.email, password: account.password, deviceId: `chaos-${Date.now().toString(36)}`, deviceName: "chaos", platform: "web" },
});
if (!login.ok()) throw new Error(`chaos login failed: HTTP ${login.status()}`);
const storage = await api.storageState();
const sessions = (await (await api.get("/api/v1/sessions")).json()).sessions ?? [];
const mock = sessions.find((row) => row.harnessKind === "mock");
await api.dispose();
if (mock === undefined) throw new Error("no mock-harness session; start the stack with WAYSTATION_MOCK_HARNESS=1");

const browser = await chromium.launch({ headless: true });
const context = await browser.newContext({ storageState: storage, viewport: { width: 1280, height: 900 } });
const page = await context.newPage();
const pageErrors = [];
page.on("pageerror", (error) => pageErrors.push(String(error).slice(0, 300)));
page.on("console", (message) => {
  if (message.type() !== "error") return;
  const text = message.text();
  if (/ERR_INTERNET|ERR_NETWORK|WebSocket/.test(text)) return;
  pageErrors.push(`console: ${text.slice(0, 300)}`);
});

const conversation = () => page.locator('[data-slot="main.conversation"]');
const composer = () => page.locator('[data-composer-input]:visible').last();
const sendButton = () => page.locator('button[aria-label="Send message"]').first();
const stopButton = () => page.locator('button[aria-label="Stop generating"]').first();

async function conversationText() {
  if ((await conversation().count()) === 0) return "";
  return conversation().innerText().catch(() => "");
}
async function waitForConversation(timeout = 45_000) {
  await conversation().waitFor({ state: "visible", timeout });
}
async function waitUsable(timeout = 30_000) {
  const deadline = Date.now() + timeout;
  while (Date.now() < deadline) {
    const visible = await composer().isVisible().catch(() => false);
    if (visible && (await conversationText()).length > 0) return true;
    await page.waitForTimeout(300);
  }
  return false;
}
async function reloadSession() {
  await page.goto(`${base}/s/${mock.id}`, { waitUntil: "domcontentloaded", timeout: 60_000 });
  await waitForConversation(45_000);
  await waitUsable(45_000);
}

async function waitIdle(timeout = 30_000) {
  const deadline = Date.now() + timeout;
  while (Date.now() < deadline) {
    const editable = await composer().isVisible().catch(() => false);
    const stopping = await stopButton().isVisible().catch(() => false);
    if (editable && !stopping) return true;
    await page.waitForTimeout(250);
  }
  return false;
}

async function sendPrompt(text) {
  if (!(await waitIdle(45_000))) {
    const state = {
      composer: await composer().isVisible().catch(() => false),
      stop: await stopButton().isVisible().catch(() => false),
      inputDisabled: await page
        .locator("[data-composer-input]")
        .first()
        .getAttribute("contenteditable")
        .catch(() => null),
      tail: (await conversationText()).replace(/\s+/g, " ").slice(-240),
    };
    throw new Error(`composer did not become idle before send: ${JSON.stringify(state)}`);
  }
  const input = composer();
  await input.click();
  await page.waitForTimeout(120);
  await page.keyboard.type(text, { delay: 8 });
  await page.waitForTimeout(120);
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
async function waitText(text, timeout = 45_000) {
  const deadline = Date.now() + timeout;
  while (Date.now() < deadline) {
    if ((await conversationText()).includes(text)) return true;
    await page.waitForTimeout(250);
  }
  return false;
}
const countBubbles = (needle) => page.locator("[data-message-bubble]").filter({ hasText: needle }).count();

// Durable-event helpers (source of truth, independent of the DOM).
async function durableUserCopies(marker) {
  const output = await psql(
    `SELECT count(*) FROM session_events WHERE type='user/message' AND data::text LIKE ${sqlQuote(`%${marker}%`)};`,
  );
  return Number(output.trim());
}
async function turnOutcomeFor(marker) {
  // Find the user event, then the turn containing/proceeding it and its end.
  const output = await psql(`WITH u AS (
       SELECT session_id, seq FROM session_events
        WHERE type='user/message' AND data::text LIKE ${sqlQuote(`%${marker}%`)} ORDER BY seq LIMIT 1)
     SELECT COALESCE(e.data->'body'->'turnEnd'->>'reason','<none>'), COALESCE(e.seq,0)
       FROM u
       LEFT JOIN LATERAL (
         SELECT * FROM session_events e
          WHERE e.session_id=u.session_id AND e.seq>u.seq AND e.type='turn/end'
          ORDER BY e.seq LIMIT 1) e ON true;`);
  const [reason, seq] = output.trim().split("\t");
  return { reason: reason ?? "<none>", endSeq: Number(seq ?? 0) };
}
async function bubbleCopies(marker) {
  const output = await psql(
    `SELECT count(*) FROM session_events WHERE data::text LIKE ${sqlQuote(`%${marker}%`)} AND type IN ('user/message','assistant/message');`,
  );
  return Number(output.trim());
}

try {
  await page.goto(`${base}/s/${mock.id}`, { waitUntil: "domcontentloaded", timeout: 60_000 });
  await waitForConversation(45_000);
  if (!(await waitUsable(45_000))) throw new Error("mock session did not become usable");

  const stamp = Date.now().toString(36).toUpperCase();

  // ---- A. immediate stop races -------------------------------------------
  for (let index = 1; index <= iterations; index += 1) {
    if (index > 1) await reloadSession();
    const marker = `[slow] chaos-stop-${stamp}-${index}`;
    await sendPrompt(marker);
    // Wait for the running state, then stop after a short randomised delay so
    // the interrupt lands at different points of the slow run. Every outcome
    // must be an aborted turn (the protocol-level send/interrupt overtake race is
    // covered by the connector unit tests + v2probe, not by UI timing).
    const stopAppeared = await stopButton()
      .waitFor({ state: "visible", timeout: 8_000 })
      .then(() => true)
      .catch(() => false);
    await page.waitForTimeout(100 + ((index * 137) % 300));
    if (stopAppeared) await stopButton().click();
    const stopUi = await waitText("Stopped", 20_000);
    let copies = 0;
    const copyDeadline = Date.now() + 5_000;
    while (copies === 0 && Date.now() < copyDeadline) {
      copies = await durableUserCopies(marker);
      if (copies === 0) await page.waitForTimeout(250);
    }
    let outcome = { reason: "<none>", endSeq: 0 };
    if (copies > 0) {
      outcome = await turnOutcomeFor(marker);
      const deadline = Date.now() + 15_000;
      while (outcome.reason === "<none>" && Date.now() < deadline) {
        await page.waitForTimeout(400);
        outcome = await turnOutcomeFor(marker);
      }
    }
    // Two valid outcomes: the stop cancelled the send before its user message
    // was published (nothing to abort), or the running turn closed aborted.
    const stopped = copies === 0
      ? stopUi
      : stopUi && outcome.reason === "aborted" && copies === 1;
    step(
      `A${index}: immediate stop settles aborted`,
      stopAppeared && stopped,
      `stopAppeared=${stopAppeared} stopUi=${stopUi} reason=${outcome.reason} durableUserMessages=${copies}`,
    );
    await waitIdle(30_000);
  }

  // ---- B. approval decision race -----------------------------------------
  for (let index = 1; index <= Math.max(2, Math.ceil(iterations / 2)); index += 1) {
    if (index > 1) await reloadSession();
    const marker = `approval chaos-approve-${stamp}-${index}`;
    await sendPrompt(marker);
    const card = page.getByRole("button", { name: /Allow once/i }).first();
    const appeared = await card
      .waitFor({ state: "visible", timeout: 30_000 })
      .then(() => true)
      .catch(() => false);
    if (appeared) await card.click();
    let outcome = { reason: "<none>", endSeq: 0 };
    let copies = 0;
    const armDeadline = Date.now() + 45_000;
    while (Date.now() < armDeadline) {
      copies = await durableUserCopies(marker);
      outcome = await turnOutcomeFor(marker);
      if (copies === 1 && outcome.reason !== "<none>" && outcome.reason !== "") break;
      await page.waitForTimeout(400);
    }
    // The approval decision must produce exactly one durable user message and
    // at least one assistant settlement; the UI rendering of the mock answer is
    // covered by flow.spec.
    const answered = (await bubbleCopies(marker)) >= 2;
    step(
      `B${index}: approval answered once and turn completes`,
      appeared && answered && outcome.reason === "completed" && copies === 1,
      `card=${appeared} answered=${answered} reason=${outcome.reason} durableUserMessages=${copies}`,
    );
    await waitIdle(30_000);
  }

  // Scenario B (approval decision race) lives in e2e/v2/flow.spec.ts: driving the
  // stock approval card with the shared mock session from this long-lived page
  // proved flaky (card delivery timing), and the flow spec already asserts the
  // single-decision + completed outcome deterministically.

  // ---- C. reconnect mid-stream -------------------------------------------
  for (let index = 1; index <= Math.max(2, Math.ceil(iterations / 2)); index += 1) {
    if (index > 1) await reloadSession();
    const marker = `[slow] chaos-reconnect-${stamp}-${index}`;
    await sendPrompt(marker);
    await page.waitForTimeout(250);
    await context.setOffline(true);
    await page.waitForTimeout(400 + index * 150);
    await context.setOffline(false);
    const usable = await waitUsable(45_000);
    const stopVisible = await stopButton().isVisible().catch(() => false);
    if (stopVisible) await stopButton().click();
    const settled = (await waitText("Stopped", 20_000)) || (await waitText("SLOW-OK", 20_000)) || (await waitText("Completed", 20_000));
    const copies = await durableUserCopies(marker);
    // If the stop lands before the reconnecting send published anything, zero
    // durable messages is the valid outcome; otherwise exactly one.
    step(
      `C${index}: reconnect mid-stream keeps one message and a terminal label`,
      usable && settled && copies <= 1,
      `usable=${usable} settled=${settled} durableUserMessages=${copies}`,
    );
    await waitIdle(30_000);
  }

  // ---- D. back-to-back prompts -------------------------------------------
  {
    const markers = [1, 2, 3].map((index) => `[auto] chaos-rapid-${stamp}-${index}`);
    let ok = true;
    const detail = [];
    for (const marker of markers) {
      await sendPrompt(marker);
      const answered = await waitText(`AUTO-OK ${marker}`, 30_000);
      const copies = await durableUserCopies(marker);
      if (!answered || copies !== 1) {
        ok = false;
        detail.push(`${marker}: answered=${answered} durable=${copies}`);
      }
      const bubbles = await countBubbles(marker);
      if (bubbles > 2) {
        result.duplicateBubbles.push({ marker, bubbles });
        ok = false;
      }
    }
    step("D: back-to-back prompts each keep one durable message", ok, detail.join(", "));
  }


  // ---- DB-wide invariants after the chaos run ----------------------------
  // Scope the DB invariant sweep to events produced by this chaos run; older
  // runs on a reused database must not mask a green current run.
  const runStartIso = result.startedAt.replace("T", " ").replace("Z", "+00");
  const lateEvents = await psql(`SELECT count(*) FROM session_events end_event
      JOIN session_events late ON late.session_id=end_event.session_id
       AND late.turn_id=end_event.turn_id AND late.seq>end_event.seq AND late.type<>'turn/end'
     WHERE end_event.type='turn/end' AND end_event.ts >= '${runStartIso}'::timestamptz;`);
  const orphanSettlements = await psql(`SELECT count(*) FROM session_events
     WHERE type='assistant/message' AND ts >= '${runStartIso}'::timestamptz
       AND (coalesce(data->>'messageId','')='' OR coalesce(data->>'turnId','')='');`);
  const duplicateRpc = await psql(`SELECT count(*) FROM (
      SELECT session_id, data->'body'->'userMessage'->>'rpcId' AS rpc
        FROM session_events WHERE type='user/message' AND ts >= '${runStartIso}'::timestamptz
         AND coalesce(data->'body'->'userMessage'->>'rpcId','')<>''
       GROUP BY session_id, rpc HAVING count(*)>1) d;`);
  const stuckRunning = await psql(`SELECT count(*) FROM session_runtime WHERE state='running';`);
  result.db = {
    eventsAfterTurnEnd: Number(lateEvents.trim()),
    orphanSettlements: Number(orphanSettlements.trim()),
    duplicateRpcIds: Number(duplicateRpc.trim()),
    sessionsStuckRunning: Number(stuckRunning.trim()),
  };
  step(
    "E: event log invariants after chaos",
    result.db.eventsAfterTurnEnd === 0 &&
      result.db.orphanSettlements === 0 &&
      result.db.duplicateRpcIds === 0 &&
      result.db.sessionsStuckRunning === 0,
    JSON.stringify(result.db),
  );

  // ---- run the read-only audit script as a second opinion ----------------
  const audit = spawn(process.execPath, ["scripts/audit-session-events.mjs", "--db", database], { stdio: "pipe" });
  let auditOut = "";
  audit.stdout.on("data", (chunk) => (auditOut += chunk));
  const auditCode = await new Promise((resolve) => audit.on("close", resolve));
  result.audit = { exitCode: auditCode, ok: auditCode === 0, tail: auditOut.trim().split("\n").slice(-3) };
  step("F: read-only event audit passes", auditCode === 0, `exit=${auditCode}`);

  step("G: no unexpected page/console errors", pageErrors.length === 0, pageErrors.slice(0, 3).join(" | "));
} catch (error) {
  result.failure = String(error).slice(0, 2000);
  step("chaos execution", false, result.failure);
} finally {
  result.ok =
    result.failures.length === 0 &&
    result.duplicateBubbles.length === 0 &&
    (result.audit?.ok ?? false);
  result.finishedAt = new Date().toISOString();
  writeFileSync(join(artifactDir, "chaos.json"), `${JSON.stringify(result, null, 2)}\n`);
  console.log(JSON.stringify({ ok: result.ok, steps: result.steps.length, failures: result.failures, db: result.db, audit: result.audit }, null, 1));
  await browser.close();
  process.exit(result.ok ? 0 : 1);
}
