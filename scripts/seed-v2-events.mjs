#!/usr/bin/env node
// Seed deterministic synthetic v2 sessions directly into the isolated test
// PostgreSQL database.
//
//   node scripts/seed-v2-events.mjs [--turns N]
//
// Sessions (fixed ids, always delete/replace, never any other id):
//   e2e-v2-long-history-0001   ~10 000 ConversationEvents / 1667 complete turns
//   e2e-v2-short-history-0001  3 complete turns (Load earlier disappears once all loaded)
//   e2e-v2-one-turn-0001       1 complete turn (no "Load earlier")
//   e2e-v2-empty-0001          0 events (no "Load earlier")
//   e2e-v2-image-0001          image history (only with --image-asset)
//
// The rows are the same facts the server writes for a real connector batch:
// session_events (denormalised columns + protojson `data`), session_turn_index,
// session_event_coverage and agent_sessions.{earliest,latest}_seq. This is a
// seed, not a second writer: it only touches the three e2e session ids above and
// the script is safe to re-run.
//
// Environment:
//   AW_ACCOUNT       test account json (default $E2E_RUNTIME_DIR/state/account.json)
//   E2E_DB_CONTAINER postgres docker   (default waystation-postgres)
//   E2E_DB_NAME      E2E database      (defaults to the isolated E2E database)
//   E2E_DB_USER      postgres user     (default waystation)
//
// Never points at the production database: E2E_DB_NAME is refused unless it is a
// known E2E database name.
import { spawn } from "node:child_process";
import { readFileSync } from "node:fs";
import { homedir } from "node:os";
import { join } from "node:path";

const LONG_SESSION = "e2e-v2-long-history-0001";
const SHORT_SESSION = "e2e-v2-short-history-0001";
const ONE_TURN_SESSION = "e2e-v2-one-turn-0001";
const EMPTY_SESSION = "e2e-v2-empty-0001";
const IMAGE_SESSION = "e2e-v2-image-0001";
const DEFAULT_TURNS = 1667; // 1667 * 6 = 10 002 events
const QA_DATABASES = new Set(["waystation_v1", process.env.E2E_ALLOW_DB ?? ""]);

function arg(name, fallback) {
  const index = process.argv.indexOf(`--${name}`);
  return index >= 0 && process.argv[index + 1] !== undefined ? process.argv[index + 1] : fallback;
}

const imageAsset = arg("image-asset", "");
const imageOnly = process.argv.includes("--image-only");
const turns = Number.parseInt(arg("turns", String(DEFAULT_TURNS)), 10);
if (!Number.isFinite(turns) || turns < 3) throw new Error(`--turns must be >= 3 (got ${turns})`);
if (imageOnly && imageAsset === "") throw new Error("--image-only requires --image-asset <id>");

const accountPath =
  process.env.AW_ACCOUNT ?? join(process.env.E2E_RUNTIME_DIR ?? "/tmp/waystation-e2e", "state/account.json");
const account = JSON.parse(readFileSync(accountPath, "utf8"));
const container = process.env.E2E_DB_CONTAINER ?? "waystation-postgres";
const database = process.env.E2E_DB_NAME ?? "waystation_v1";
const dbUser = process.env.E2E_DB_USER ?? "waystation";
if (!QA_DATABASES.has(database)) {
  throw new Error(`refusing to seed non-E2E database "${database}" (set E2E_ALLOW_DB to override)`);
}

const psqlArgs = ["sudo", "-n", "docker", "exec", "-i", container, "psql", "-v", "ON_ERROR_STOP=1", "-q", "-At", "-F", "|", "-U", dbUser, "-d", database];

/** Pipe one SQL script into psql on stdin. Resolves stdout. */
function psql(sql) {
  return new Promise((resolve, reject) => {
    const child = spawn(psqlArgs[0], psqlArgs.slice(1), { stdio: ["pipe", "pipe", "pipe"] });
    let stdout = "";
    let stderr = "";
    child.stdout.on("data", (chunk) => (stdout += chunk));
    child.stderr.on("data", (chunk) => (stderr += chunk));
    child.on("error", reject);
    child.on("close", (code) => {
      if (code === 0) resolve(stdout);
      else reject(new Error(`psql exited ${code}: ${stderr.trim().slice(0, 2000)}`));
    });
    child.stdin.end(sql);
  });
}

function sqlQuote(value) {
  return `'${String(value).replace(/'/g, "''")}'`;
}

/** Convert JS rows to chunked multi-row INSERT statements. */
function insertChunks(table, columns, rows, chunkSize = 500) {
  const statements = [];
  for (let start = 0; start < rows.length; start += chunkSize) {
    const chunk = rows.slice(start, start + chunkSize);
    statements.push(
      `INSERT INTO ${table} (${columns.join(",")}) VALUES\n${chunk.map((row) => `(${row.join(",")})`).join(",\n")};`,
    );
  }
  return statements.join("\n");
}

function eventRows(sessionId, turnCount, { startMs = Date.UTC(2026, 10, 1, 0, 0, 0) } = {}) {
  const events = [];
  const turnIndexRows = [];
  let seq = 0;
  const ordinal = (seqNo) => `${String(seqNo).padStart(20, "0")}:010`;
  for (let turn = 1; turn <= turnCount; turn += 1) {
    const turnId = `turn_e2e_${String(turn).padStart(5, "0")}`;
    const stepId = `step_e2e_${String(turn).padStart(5, "0")}`;
    const userMessageId = `msg_e2e_user_${String(turn).padStart(5, "0")}`;
    const assistantMessageId = `msg_e2e_agent_${String(turn).padStart(5, "0")}`;
    const rpcId = `e2e-rpc-${String(turn).padStart(5, "0")}`;
    const ts = startMs + turn * 60_000;
    const firstSeq = seq + 1;
    const push = (type, body, extra = {}) => {
      seq += 1;
      events.push({
        surface: { append: {} },
        tsUnixMs: String(ts),
        synthetic: true,
        seq: String(seq),
        eventId: `evt_e2e_${String(turn).padStart(5, "0")}_${String(seq % 6 || 6)}`,
        type,
        body,
        sourceOrdinal: ordinal(seq),
        ...extra,
      });
      return seq;
    };

    push("turn/start", { turnStart: { turnIndex: turn } }, { turnId });
    push("step/start", { stepStart: { stepIndex: 1, turnIndex: turn } }, { turnId, stepId });
    // user/message carries no turn_id in a server capture; the fold pairs it
    // with the open turn by seq.
    push(
      "user/message",
      { userMessage: { rpcId, content: [{ text: { text: `E2E-LONG prompt turn ${turn}` } }] } },
      { messageId: userMessageId, clientMessageId: rpcId },
    );
    push("step/end", { stepEnd: { stepIndex: 1, turnIndex: turn } }, { turnId, stepId });
    push(
      "assistant/message",
      { assistantMessage: { content: [{ text: { text: `E2E-LONG answer turn ${turn}` } }] } },
      { turnId, stepId, messageId: assistantMessageId },
    );
    const endSeq = push("turn/end", { turnEnd: { reason: "completed", turnIndex: turn } }, { turnId });
    turnIndexRows.push(
      [sqlQuote(sessionId), sqlQuote(turnId), String(turn), String(firstSeq), String(endSeq), sqlQuote("completed")],
    );
  }
  return { events, turnIndexRows };
}

/**
 * Two complete turns with image history: an assistant image reply in turn 1 and a user
 * image prompt in turn 2. The asset id is an AW attachment uploaded through the
 * normal REST route by the e2e spec; the server decorates a fresh signed URL on
 * read, and the fused client resolves the bytes through the DSH attachment
 * bridge.
 */
function imageEventRows(sessionId, assetId) {
  const events = [];
  const turnIndexRows = [];
  const startMs = Date.UTC(2026, 10, 22, 0, 0, 0);
  let seq = 0;
  const ordinal = (seqNo) => `${String(seqNo).padStart(20, "0")}:010`;
  const push = (turnId, stepId, type, body, extra = {}, offset = 0) => {
    seq += 1;
    events.push({
      surface: { append: {} },
      tsUnixMs: String(startMs + offset),
      synthetic: true,
      seq: String(seq),
      eventId: `evt_e2e_image_${String(seq).padStart(4, "0")}`,
      type,
      body,
      sourceOrdinal: ordinal(seq),
      ...(turnId ? { turnId } : {}),
      ...(stepId ? { stepId } : {}),
      ...extra,
    });
    return seq;
  };
  const imageBlock = {
    image: {
      alt: "e2e image",
      asset: { assetId, mime: "", name: "", size: "0", sha256: "" },
    },
  };

  // Turn 1: assistant replies with an image.
  {
    const turnId = "turn_e2e_image_00001";
    const stepId = "step_e2e_image_00001";
    const firstSeq = seq + 1;
    push(turnId, "", "turn/start", { turnStart: { turnIndex: 1 } }, {}, 60_000);
    push(turnId, stepId, "step/start", { stepStart: { stepIndex: 1, turnIndex: 1 } }, {}, 60_100);
    push(
      turnId,
      "",
      "user/message",
      { userMessage: { rpcId: "e2e-image-rpc-1", content: [{ text: { text: "E2E-IMAGE prompt one" } }] } },
      { messageId: "msg_e2e_image_user_00001", clientMessageId: "e2e-image-rpc-1" },
      60_200,
    );
    push(turnId, stepId, "step/end", { stepEnd: { stepIndex: 1, turnIndex: 1 } }, {}, 60_300);
    push(
      turnId,
      stepId,
      "assistant/message",
      {
        assistantMessage: {
          content: [{ text: { text: "Here is the screenshot:" } }, imageBlock],
        },
      },
      { messageId: "msg_e2e_image_agent_00001" },
      60_400,
    );
    const endSeq = push(turnId, "", "turn/end", { turnEnd: { reason: "completed", turnIndex: 1 } }, {}, 60_500);
    turnIndexRows.push([sqlQuote(sessionId), sqlQuote(turnId), "1", String(firstSeq), String(endSeq), sqlQuote("completed")]);
  }
  // Turn 2: the user sends an image plus text.
  {
    const turnId = "turn_e2e_image_00002";
    const stepId = "step_e2e_image_00002";
    const firstSeq = seq + 1;
    push(turnId, "", "turn/start", { turnStart: { turnIndex: 2 } }, {}, 120_000);
    push(
      turnId,
      "",
      "user/message",
      {
        userMessage: {
          rpcId: "e2e-image-rpc-2",
          content: [{ text: { text: "E2E-IMAGE prompt two" } }, imageBlock],
        },
      },
      { messageId: "msg_e2e_image_user_00002", clientMessageId: "e2e-image-rpc-2" },
      120_100,
    );
    push(turnId, stepId, "step/start", { stepStart: { stepIndex: 1, turnIndex: 2 } }, {}, 120_200);
    push(
      turnId,
      stepId,
      "assistant/message",
      { assistantMessage: { content: [{ text: { text: "E2E-IMAGE answer two" } }] } },
      { messageId: "msg_e2e_image_agent_00002" },
      120_300,
    );
    push(turnId, stepId, "step/end", { stepEnd: { stepIndex: 1, turnIndex: 2 } }, {}, 120_400);
    const endSeq = push(turnId, "", "turn/end", { turnEnd: { reason: "completed", turnIndex: 2 } }, {}, 120_500);
    turnIndexRows.push([sqlQuote(sessionId), sqlQuote(turnId), "2", String(firstSeq), String(endSeq), sqlQuote("completed")]);
  }
  return { events, turnIndexRows };
}

function eventsInsert(sessionId, events) {
  const rows = events.map((event) => {
    const ts = new Date(Number(event.tsUnixMs)).toISOString();
    return [
      sqlQuote(sessionId),
      sqlQuote(event.seq),
      sqlQuote(event.eventId),
      sqlQuote(event.type),
      sqlQuote(ts),
      sqlQuote(event.turnId ?? ""),
      sqlQuote(event.stepId ?? ""),
      sqlQuote(event.messageId ?? ""),
      "''",
      "''",
      `${sqlQuote(JSON.stringify(event))}::jsonb`,
      "false",
      sqlQuote(event.sourceOrdinal ?? ""),
    ];
  });
  return insertChunks(
    "session_events",
    [
      "session_id",
      "seq",
      "event_id",
      "type",
      "ts",
      "turn_id",
      "step_id",
      "message_id",
      "attempt_id",
      "call_id",
      "data",
      "ignorable",
      "source_ordinal",
    ],
    rows,
  );
}

async function resolveOwner() {
  const output = await psql(
    `SELECT u.id || '|' || d.id || '|' || h.id FROM users u
       JOIN devices d ON d.user_id = u.id
       JOIN harnesses h ON h.host_id = d.id
      WHERE lower(u.email) = lower(${sqlQuote(account.email)}) AND h.kind = 'mock'
      ORDER BY d.created_at LIMIT 1;`,
  );
  const [userId, hostId, harnessId] = output.trim().split("|");
  if (!userId || !hostId || !harnessId) {
    throw new Error(
      `no (user, device, mock harness) tuple for ${account.email}; is the isolated stack up with WAYSTATION_MOCK_HARNESS=1?`,
    );
  }
  return { userId, hostId, harnessId };
}

const SESSION_COLUMNS = [
  "id",
  "user_id",
  "host_id",
  "harness_id",
  "native_session_id",
  "origin",
  "title",
  "cwd",
  "native_created_at",
  "native_updated_at",
  "latest_native_msg_id",
  "latest_seq",
  "earliest_seq",
  "materialization",
  "materialized_at",
  "last_read_seq",
];

function sessionValues({ sessionId, owner, title, latestSeq, earliestSeq, nativeSessionId, updatedMs, latestMessageId }) {
  const updated = new Date(updatedMs).toISOString();
  return [
    sqlQuote(sessionId),
    sqlQuote(owner.userId),
    sqlQuote(owner.hostId),
    sqlQuote(owner.harnessId),
    sqlQuote(nativeSessionId),
    sqlQuote("scanned"),
    sqlQuote(title),
    sqlQuote("/tmp/e2e-v2-seeded"),
    sqlQuote(updated),
    sqlQuote(updated),
    sqlQuote(latestMessageId),
    String(latestSeq),
    String(earliestSeq),
    sqlQuote("materialized"),
    sqlQuote(updated),
    "0",
  ];
}

async function main() {
  const owner = await resolveOwner();
  const long = eventRows(LONG_SESSION, turns);
  const lastLongEvent = long.events[long.events.length - 1];
  const firstLongEvent = long.events[0];
  const longUpdated = Number(lastLongEvent.tsUnixMs);

  const short = eventRows(SHORT_SESSION, 3, { startMs: Date.UTC(2026, 10, 19, 0, 0, 0) });
  const shortLast = short.events[short.events.length - 1];
  const shortUpdated = Number(shortLast.tsUnixMs);
  const oneTurn = eventRows(ONE_TURN_SESSION, 1, { startMs: Date.UTC(2026, 10, 20, 0, 0, 0) });
  const oneLast = oneTurn.events[oneTurn.events.length - 1];
  const oneUpdated = Number(oneLast.tsUnixMs);

  const image = imageAsset === "" ? null : imageEventRows(IMAGE_SESSION, imageAsset);
  const sessions = [
    sessionValues({
      sessionId: LONG_SESSION,
      owner,
      title: `E2E long history (${long.events.length} events)`,
      latestSeq: long.events.length,
      earliestSeq: 1,
      nativeSessionId: "e2e-long-history",
      updatedMs: longUpdated,
      latestMessageId: `msg_e2e_agent_${String(turns).padStart(5, "0")}`,
    }),
    sessionValues({
      sessionId: SHORT_SESSION,
      owner,
      title: "E2E short history",
      latestSeq: short.events.length,
      earliestSeq: 1,
      nativeSessionId: "e2e-short-history",
      updatedMs: shortUpdated,
      latestMessageId: "msg_e2e_agent_00003",
    }),
    sessionValues({
      sessionId: ONE_TURN_SESSION,
      owner,
      title: "E2E one turn",
      latestSeq: oneTurn.events.length,
      earliestSeq: 1,
      nativeSessionId: "e2e-one-turn",
      updatedMs: oneUpdated,
      latestMessageId: "msg_e2e_agent_00001",
    }),
    ...(image === null
      ? []
      : [
          sessionValues({
            sessionId: IMAGE_SESSION,
            owner,
            title: "E2E image history",
            latestSeq: image.events.length,
            earliestSeq: 1,
            nativeSessionId: "e2e-image",
            updatedMs: Number(image.events[image.events.length - 1].tsUnixMs),
            latestMessageId: "msg_e2e_image_agent_00002",
          }),
        ]),
    sessionValues({
      sessionId: EMPTY_SESSION,
      owner,
      title: "E2E empty session",
      latestSeq: 0,
      earliestSeq: 0,
      nativeSessionId: "e2e-empty",
      updatedMs: Date.UTC(2026, 10, 21, 0, 0, 0),
      latestMessageId: "",
    }),
  ];

  const imageCoverage = image === null
    ? []
    : [[sqlQuote(IMAGE_SESSION), "1", String(image.events.length), "true", sqlQuote(image.events[0].sourceOrdinal), sqlQuote(image.events[image.events.length - 1].sourceOrdinal)]];
  const coverageRows = imageOnly
    ? imageCoverage
    : [
        [sqlQuote(LONG_SESSION), "1", String(long.events.length), "true", sqlQuote(firstLongEvent.sourceOrdinal), sqlQuote(lastLongEvent.sourceOrdinal)],
        [sqlQuote(SHORT_SESSION), "1", String(short.events.length), "true", sqlQuote(short.events[0].sourceOrdinal), sqlQuote(shortLast.sourceOrdinal)],
        [sqlQuote(ONE_TURN_SESSION), "1", String(oneTurn.events.length), "true", sqlQuote(oneTurn.events[0].sourceOrdinal), sqlQuote(oneLast.sourceOrdinal)],
        [sqlQuote(EMPTY_SESSION), "0", "0", "true", "''", "''"],
        ...imageCoverage,
      ];

  // --image-only must not delete the sessions other specs rely on.
  const seededSessions = imageOnly
    ? [IMAGE_SESSION]
    : image === null
      ? [LONG_SESSION, SHORT_SESSION, ONE_TURN_SESSION, EMPTY_SESSION]
      : [LONG_SESSION, SHORT_SESSION, ONE_TURN_SESSION, EMPTY_SESSION, IMAGE_SESSION];
  const ids = seededSessions.map(sqlQuote).join(",");
  const sessionsToInsert = imageOnly
    ? sessions.filter((row) => row[0] === sqlQuote(IMAGE_SESSION))
    : sessions;
  const script = [
    "BEGIN;",
    `DELETE FROM agent_sessions WHERE id IN (${ids});`,
    insertChunks("agent_sessions", SESSION_COLUMNS, sessionsToInsert, 3),
    ...(imageOnly
      ? [eventsInsert(IMAGE_SESSION, image.events)]
      : [
          eventsInsert(LONG_SESSION, long.events),
          eventsInsert(SHORT_SESSION, short.events),
          eventsInsert(ONE_TURN_SESSION, oneTurn.events),
          ...(image === null ? [] : [eventsInsert(IMAGE_SESSION, image.events)]),
        ]),
    insertChunks(
      "session_turn_index",
      ["session_id", "turn_id", "turn_index", "start_seq", "end_seq", "status"],
      imageOnly
        ? image.turnIndexRows
        : [...long.turnIndexRows, ...short.turnIndexRows, ...oneTurn.turnIndexRows, ...(image === null ? [] : image.turnIndexRows)],
    ),
    insertChunks(
      "session_event_coverage",
      ["session_id", "earliest_seq", "latest_seq", "backfill_complete", "native_first_ordinal", "native_last_ordinal"],
      coverageRows,
      3,
    ),
    "COMMIT;",
  ].join("\n");

  const started = Date.now();
  await psql(script);
  const durationMs = Date.now() - started;

  console.log(
    JSON.stringify({
      ok: true,
      account: account.email,
      database,
      durationMs,
      longSession: { id: LONG_SESSION, turns, events: long.events.length },
      shortSession: { id: SHORT_SESSION, turns: 3, events: short.events.length },
      oneTurnSession: { id: ONE_TURN_SESSION, turns: 1, events: oneTurn.events.length },
      emptySession: { id: EMPTY_SESSION, events: 0 },
      ...(image === null ? {} : { imageSession: { id: IMAGE_SESSION, events: image.events.length, assetId: imageAsset } }),
    }),
  );
}

main().catch((error) => {
  console.error(`seed-v2-events: ${error.message}`);
  process.exit(1);
});
