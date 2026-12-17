import { execFileSync } from "node:child_process";
import { expect, test, type Page } from "@playwright/test";
import { BASE_URL } from "./support/config";
import { conversation, countOccurrences, waitForConversation, writeArtifact } from "./support/helpers";

/**
 * Load earlier on a session whose turns are far larger than one server fetch
 * page (streaming assistant/delta events). The production long live session has
 * turns of 500-3181 events, so a single 500-event page starts mid-turn and used
 * to render an answer without its prompt; one click must bring at least one
 * complete turn and repeated clicks must walk to the native start.
 */
const SESSION_ID = "e2e-v2-giant-turns-0001";
const TURNS = [600, 900, 1306]; // delta counts for turn 1..3

function psql(sql: string): string {
  const container = process.env.E2E_DB_CONTAINER ?? "waystation-postgres";
  return execFileSync(
    "sudo",
    ["-n", "docker", "exec", "-i", container, "psql", "-v", "ON_ERROR_STOP=1", "-q", "-At", "-U", "waystation", "-d", "waystation_v1"],
    { encoding: "utf8", input: sql, timeout: 120_000 },
  ).trim();
}

function sqlQuote(value: string | number): string {
  return `'${String(value).replace(/'/g, "''")}'`;
}

function giantTurnSession(): { events: string[]; turnRows: string[] } {
  const startMs = Date.UTC(2026, 10, 28, 0, 0, 0);
  const events: string[] = [];
  const turnRows: string[] = [];
  let seq = 0;
  const push = (turnId: string, stepId: string, type: string, body: unknown, extra: Record<string, unknown> = {}): number => {
    seq += 1;
    events.push(
      JSON.stringify({
        surface: { append: {} },
        tsUnixMs: String(startMs + seq * 1000),
        synthetic: true,
        seq: String(seq),
        eventId: `evt_e2e_giant_${String(seq).padStart(5, "0")}`,
        type,
        body,
        sourceOrdinal: `${String(seq).padStart(20, "0")}:010`,
        ...extra,
      }),
    );
    return seq;
  };
  TURNS.forEach((deltaCount, index) => {
    const turn = index + 1;
    const turnId = `turn_e2e_giant_${turn}`;
    const stepId = `step_e2e_giant_${turn}`;
    const messageId = `msg_e2e_giant_agent_${turn}`;
    const firstSeq = seq + 1;
    push(turnId, "", "turn/start", { turnStart: { turnIndex: turn } }, { turnId });
    push(turnId, stepId, "step/start", { stepStart: { stepIndex: 1, turnIndex: turn } }, { turnId, stepId });
    push(
      turnId,
      "",
      "user/message",
      { userMessage: { rpcId: `e2e-giant-rpc-${turn}`, content: [{ text: { text: `E2E-GIANT prompt turn ${turn}` } }] } },
      { messageId: `msg_e2e_giant_user_${turn}`, clientMessageId: `e2e-giant-rpc-${turn}` },
    );
    for (let delta = 0; delta < deltaCount; delta += 1) {
      push(
        turnId,
        stepId,
        "assistant/delta",
        { assistantDelta: { blockIndex: 0, chunk: { text: { text: `stream-${turn}-${delta} ` } } } },
        { turnId, stepId, messageId },
      );
    }
    push(
      turnId,
      stepId,
      "assistant/message",
      { assistantMessage: { content: [{ text: { text: `E2E-GIANT answer turn ${turn}` } }], stopReason: "stop" } },
      { turnId, stepId, messageId },
    );
    push(turnId, stepId, "step/end", { stepEnd: { stepIndex: 1, turnIndex: turn } }, { turnId, stepId });
    const endSeq = push(turnId, "", "turn/end", { turnEnd: { reason: "completed", turnIndex: turn } }, { turnId });
    turnRows.push(
      `(${sqlQuote(SESSION_ID)},${sqlQuote(turnId)},${turn},${firstSeq},${endSeq},'completed')`,
    );
  });
  return { events, turnRows };
}

function seedGiantSession(): void {
  const { events, turnRows } = giantTurnSession();
  const eventRows = events.map((raw) => {
    const event = JSON.parse(raw) as { seq: string; eventId: string; type: string; turnId?: string; stepId?: string; messageId?: string; tsUnixMs: string; sourceOrdinal: string };
    return `(${sqlQuote(SESSION_ID)},${event.seq},${sqlQuote(event.eventId)},${sqlQuote(event.type)},to_timestamp(${Number(event.tsUnixMs)}/1000.0),${sqlQuote(event.turnId ?? "")},${sqlQuote(event.stepId ?? "")},${sqlQuote(event.messageId ?? "")},'','',${sqlQuote(raw)}::jsonb,false,${sqlQuote(event.sourceOrdinal)})`;
  });
  const chunked: string[] = [];
  for (let index = 0; index < eventRows.length; index += 400) {
    chunked.push(
      `INSERT INTO session_events (session_id,seq,event_id,type,ts,turn_id,step_id,message_id,attempt_id,call_id,data,ignorable,source_ordinal) VALUES\n${eventRows.slice(index, index + 400).join(",\n")};`,
    );
  }
  const sql = [
    "BEGIN;",
    `DELETE FROM agent_sessions WHERE id=${sqlQuote(SESSION_ID)};`,
    `INSERT INTO agent_sessions (id,user_id,host_id,harness_id,native_session_id,origin,title,cwd,native_created_at,native_updated_at,latest_native_msg_id,latest_seq,earliest_seq,materialization,materialized_at,last_read_seq)
     SELECT ${sqlQuote(SESSION_ID)},user_id,host_id,harness_id,'e2e-giant-turns','scanned','E2E giant streaming turns','/tmp/e2e-v2-seeded',now(),now(),'msg_e2e_giant_agent_3',${events.length},1,'materialized',now(),0
     FROM agent_sessions WHERE id='e2e-v2-long-history-0001';`,
    ...chunked,
    `INSERT INTO session_turn_index (session_id,turn_id,turn_index,start_seq,end_seq,status) VALUES\n${turnRows.join(",\n")};`,
    `INSERT INTO session_event_coverage (session_id,earliest_seq,latest_seq,backfill_complete,native_first_ordinal,native_last_ordinal)
     VALUES (${sqlQuote(SESSION_ID)},1,${events.length},true,'00000000000000000001:010','${String(events.length).padStart(20, "0")}:010');`,
    "COMMIT;",
  ].join("\n");
  psql(sql);
}

const loadEarlier = (page: Page) => page.locator("[data-chat-history] button").first();

async function historyEdge(page: Page): Promise<{ exists: boolean; disabled: boolean; status: string | null }> {
  return page.evaluate(() => {
    const edge = document.querySelector("[data-chat-history]");
    const button = edge?.querySelector("button");
    return {
      exists: edge !== null,
      disabled: !(button instanceof HTMLButtonElement) || button.disabled,
      status: edge?.getAttribute("data-chat-history") ?? null,
    };
  });
}

async function text(page: Page): Promise<string> {
  return conversation(page).innerText();
}

/** True when the first rendered turn content is a prompt (no orphan answer at the top). */
function startsWithPrompt(value: string): boolean {
  const index = value.indexOf("E2E-GIANT");
  if (index < 0) return false;
  return value.slice(index).startsWith("E2E-GIANT prompt");
}

function psqlAvailable(): boolean {
  try {
    psql("SELECT 1");
    return true;
  } catch {
    return false;
  }
}

test("one click brings a complete giant turn instead of a prompt-less answer", async ({ page }) => {
  // Seeds a delta-heavy session directly into the isolated stack's database;
  // skips only when that database is not reachable.
  test.skip(!psqlAvailable(), "isolated stack database unavailable (dev-only harness)");
  test.slow();
  test.setTimeout(300_000);
  page.on("console", (message) => {
    if (message.type() === "error") console.log(`[browser:error] ${message.text().slice(0, 300)}`);
  });
  page.on("pageerror", (error) => console.log(`[pageerror] ${String(error).slice(0, 300)}`));
  seedGiantSession();
  await page.goto(`${BASE_URL}/s/${SESSION_ID}`, { waitUntil: "domcontentloaded", timeout: 60_000 });
  await waitForConversation(page, 45_000);
  await expect
    .poll(async () => countOccurrences(await text(page), "E2E-GIANT answer turn 3"), { timeout: 45_000, message: "first paint never rendered the newest giant turn" })
    .toBeGreaterThan(0);
  const firstPaint = await text(page);
  const firstPaintOrphan = !startsWithPrompt(firstPaint);
  await page.screenshot({ path: "test-results/giant-turns-before.png", fullPage: false });

  const steps: Array<{ click: number; completeTurn: boolean }> = [];
  let clicks = 0;
  for (let click = 1; click <= 8; click += 1) {
    const before = await historyEdge(page);
    if (!before.exists || before.disabled || before.status === "error") break;
    await loadEarlier(page).evaluate((element) => (element as HTMLElement).click());
    // Wait for the click's multi-page loop to finish loading/processing. The
    // 0.3 control changes label while in flight and disables at the start.
    const settleDeadline = Date.now() + 30_000;
    while (Date.now() < settleDeadline) {
      const state = await historyEdge(page);
      if (!state.exists || state.disabled || state.status === "error") break;
      if (state.status !== "loading") break;
      await page.waitForTimeout(100);
    }
    await page.waitForTimeout(300);
    steps.push({ click, completeTurn: startsWithPrompt(await text(page)) });
    clicks = click;
    const after = await historyEdge(page);
    if (!after.exists || after.disabled || after.status === "error") break;
  }
  const after = await text(page);
  const reachedStart = after.includes("E2E-GIANT prompt turn 1");
  await page.screenshot({ path: "test-results/giant-turns-after.png", fullPage: false });
  const result = {
    sessionId: SESSION_ID,
    firstPaintOrphan,
    firstPaintHead: firstPaint.slice(0, 400),
    clicks,
    everyClickCompleteTurn: steps.every((step) => step.completeTurn),
    steps,
    afterHead: after.slice(0, 400),
    measuredAt: new Date().toISOString(),
  };
  const artifact = writeArtifact("giant-turns-load-earlier.json", result);
  console.log(`[giant] clicks=${clicks} firstPaintOrphan=${firstPaintOrphan} -> ${artifact}`);

  // Pre-fix one click added a single 500-event page that started mid-turn and
  // rendered a prompt-less answer; the multi-page loop must end on a turn/start
  // (0.3 may load all remaining giant turns in a single click).
  expect(clicks).toBeGreaterThanOrEqual(1);
  expect(steps[0]!.completeTurn, "first click left a prompt-less answer at the top").toBe(true);
  expect(result.everyClickCompleteTurn, `orphan turn boundary: ${JSON.stringify(steps)}`).toBe(true);
  expect(reachedStart, "walk did not reach turn 1").toBe(true);
});

test.afterAll(() => {
  // Do not leave the synthetic giant session in the shared catalog: later specs
  // open sessions by tree row and the extra row can push them out of the
  // recent-view limit.
  if (psqlAvailable()) psql(`DELETE FROM agent_sessions WHERE id=${sqlQuote(SESSION_ID)};`);
});
