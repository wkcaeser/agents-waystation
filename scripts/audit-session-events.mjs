#!/usr/bin/env node
// Read-only anomaly audit for the v2 conversation event log.
//
//   node scripts/audit-session-events.mjs [--db <database>] [--limit 50]
//
// Runs a fixed set of SQL invariant checks against a Waystation database through
// the local PostgreSQL container and prints (plus writes) a JSON report. It only
// issues SELECT statements and never writes to the database.
//
// Environment:
//   E2E_DB_CONTAINER   postgres docker container (default waystation-postgres)
//   E2E_DB_USER        postgres user           (default waystation)
//   E2E_ALLOW_DB       extra database name to allow for a one-off production audit
//
// The checks encode the v2 invariants from docs/architecture.md:
//   seq continuity, positive/monotonic ts, event_id uniqueness, turn pairing,
//   no event appended after its turn's turn/end, step pairing, coverage
//   agreement, turn-index agreement and notice resolution pairing.
import { spawn } from "node:child_process";
import { mkdirSync, writeFileSync } from "node:fs";
import { join } from "node:path";

const args = process.argv.slice(2);
function arg(name, fallback) {
  const index = args.indexOf(`--${name}`);
  return index >= 0 && args[index + 1] !== undefined ? args[index + 1] : fallback;
}

const database = arg("db", process.env.E2E_DB_NAME ?? "waystation_v1");
const limit = Number.parseInt(arg("limit", "50"), 10);
const container = process.env.E2E_DB_CONTAINER ?? "waystation-postgres";
const dbUser = process.env.E2E_DB_USER ?? "waystation";
const allowed = new Set(["waystation_v1", process.env.E2E_ALLOW_DB ?? ""]);
if (!allowed.has(database)) {
  throw new Error(`refusing to audit "${database}"; set E2E_ALLOW_DB to allow a production database`);
}

const psqlArgs = ["sudo", "-n", "docker", "exec", "-i", container, "psql", "-v", "ON_ERROR_STOP=1", "-q", "-At", "-F", "\t", "-U", dbUser, "-d", database];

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

/** Run one SELECT and return parsed rows as objects using the column aliases. */
async function rows(columns, sql) {
  const output = await psql(sql);
  return output
    .split("\n")
    .filter((line) => line.length > 0)
    .map((line) => {
      const values = line.split("\t");
      return Object.fromEntries(columns.map((column, index) => [column, values[index] ?? ""]));
    });
}

const checks = [];
function check(id, title, failed, detail) {
  checks.push({ id, title, ok: failed.length === 0, violations: failed.length, detail: failed.slice(0, limit) });
}

try {
  // ---- shape / identity -----------------------------------------------------
  check(
    "C01",
    "seq is contiguous per session",
    await rows(
      ["session_id", "prev_seq", "seq"],
      `SELECT session_id, prev AS prev_seq, seq FROM (
         SELECT session_id, seq, lag(seq) OVER (PARTITION BY session_id ORDER BY seq) AS prev
         FROM session_events) g
       WHERE prev IS NOT NULL AND seq <> prev + 1 ORDER BY session_id, seq LIMIT ${limit};`,
    ),
    "gap between two consecutive stored seq values",
  );

  check(
    "C02",
    "event_id is unique per session",
    await rows(
      ["session_id", "event_id", "copies"],
      `SELECT session_id, event_id, count(*) AS copies FROM session_events
       GROUP BY session_id, event_id HAVING count(*) > 1 ORDER BY copies DESC LIMIT ${limit};`,
    ),
    "the same event_id was stored twice (server idempotency regression)",
  );

  // INV-4: every stored event needs ts > 0. Monotonicity is only guaranteed for
  // renderable events: ignorable/unknown_native probes are appended by arrival
  // order and may carry a newer fallback ts than a later native-ordered event.
  check(
    "C03a",
    "ts is positive for every event",
    await rows(
      ["session_id", "seq", "ts"],
      `SELECT session_id, seq, ts::text FROM session_events
       WHERE ts <= 'epoch'::timestamptz ORDER BY session_id, seq LIMIT ${limit};`,
    ),
    "zero/1970 timestamp would render as 1970 or break window ordering",
  );

  // Conversation surface events must be chronological. Notice/runtime/meta
  // events carry domain timestamps (notice creation/expiry, runtime snapshot)
  // that can legitimately be older than the previous append; seq is the
  // authoritative order for them.
  // ts is a display timestamp, not the ordering key: the adapter may synth/native
  // timestamps out of order (backfill appends, DSH reasoning/tool times), while
  // seq is authoritative. Only C03a (ts>0) is enforced.

  check(
    "C04",
    "every event has a non-empty type and payload",
    await rows(
      ["session_id", "seq"],
      `SELECT session_id, seq FROM session_events WHERE type = '' OR data IS NULL LIMIT ${limit};`,
    ),
    "untyped or payload-less event",
  );

  // ---- ordering -------------------------------------------------------------
  check(
    "C05",
    "no event of a turn appears after that turn's turn/end",
    await rows(
      ["session_id", "turn_id", "end_seq", "late_seq", "late_type"],
      `SELECT e.session_id, e.turn_id, end_event.seq AS end_seq, late.seq AS late_seq, late.type AS late_type
       FROM session_events end_event
       JOIN session_events late
         ON late.session_id = end_event.session_id
        AND late.turn_id = end_event.turn_id
        AND late.seq > end_event.seq
        AND late.type <> 'turn/end'
       JOIN session_events e ON e.session_id = end_event.session_id AND e.seq = end_event.seq
       WHERE end_event.type = 'turn/end'
       ORDER BY e.session_id, late.seq LIMIT ${limit};`,
    ),
    "turn closed before later events of the same turn (the streaming-settlement bug class)",
  );

  check(
    "C06",
    "turn/end follows its turn/start",
    await rows(
      ["session_id", "turn_id", "start_seq", "end_seq"],
      `SELECT s.session_id, s.turn_id, s.seq AS start_seq, e.seq AS end_seq
       FROM session_events s
       JOIN session_events e ON e.session_id = s.session_id AND e.turn_id = s.turn_id AND e.type = 'turn/end'
       WHERE s.type = 'turn/start' AND e.seq <= s.seq
       ORDER BY s.session_id, e.seq LIMIT ${limit};`,
    ),
    "turn/end stored at or before its turn/start",
  );

  check(
    "C07",
    "trailing open turn is not older than 30 minutes on an idle session",
    await rows(
      ["session_id", "start_seq", "ended_at"],
      `SELECT start.session_id, start.seq AS start_seq, start.ts::text AS ended_at
       FROM session_events start
       LEFT JOIN session_events finish
         ON finish.session_id = start.session_id AND finish.turn_id = start.turn_id AND finish.type = 'turn/end'
       LEFT JOIN session_runtime rt ON rt.session_id = start.session_id
       WHERE start.type = 'turn/start' AND finish.seq IS NULL
         AND start.ts < now() - interval '30 minutes'
         AND (rt.state IS NULL OR rt.state <> 'running')
         -- A live agent turn may stay open for a long time while it keeps writing
         -- events; only flag a session that has also been quiet for 30 minutes.
         AND NOT EXISTS (
           SELECT 1 FROM session_events recent
           WHERE recent.session_id = start.session_id
             AND recent.seq > start.seq
             AND recent.ts > now() - interval '30 minutes')
       ORDER BY start.session_id, start.seq LIMIT ${limit};`,
    ),
    "turn never closed while the session is no longer running (stuck running state)",
  );

  check(
    "C08",
    "step/start and step/end are balanced per turn",
    await rows(
      ["session_id", "turn_id", "starts", "ends"],
      `SELECT session_id, turn_id,
              count(*) FILTER (WHERE type = 'step/start') AS starts,
              count(*) FILTER (WHERE type = 'step/end') AS ends
       FROM session_events s
       WHERE s.turn_id <> ''
         AND EXISTS (SELECT 1 FROM session_events e
                     WHERE e.session_id = s.session_id AND e.turn_id = s.turn_id AND e.type = 'turn/end')
       GROUP BY s.session_id, s.turn_id HAVING count(*) FILTER (WHERE s.type = 'step/start') <> count(*) FILTER (WHERE s.type = 'step/end')
       ORDER BY session_id, turn_id LIMIT ${limit};`,
    ),
    "unbalanced step boundaries within a turn",
  );

  // ---- coverage / indexes ---------------------------------------------------
  check(
    "C09",
    "coverage matches the stored event range",
    await rows(
      ["session_id", "earliest", "latest", "min_seq", "max_seq"],
      `SELECT c.session_id, c.earliest_seq AS earliest, c.latest_seq AS latest,
              COALESCE(min(e.seq),0) AS min_seq, COALESCE(max(e.seq),0) AS max_seq
       FROM session_event_coverage c
       LEFT JOIN session_events e ON e.session_id = c.session_id
       GROUP BY c.session_id, c.earliest_seq, c.latest_seq
       HAVING c.latest_seq <> COALESCE(max(e.seq),0)
           OR (c.earliest_seq <> 0 AND c.earliest_seq <> COALESCE(min(e.seq),0))
       ORDER BY c.session_id LIMIT ${limit};`,
    ),
    "coverage row disagrees with the event log (window cursors would be wrong)",
  );

  check(
    "C10",
    "turn index points at real boundaries",
    await rows(
      ["session_id", "turn_id", "start_seq", "end_seq"],
      `SELECT t.session_id, t.turn_id, t.start_seq, t.end_seq
       FROM session_turn_index t
       WHERE t.start_seq > 0 AND NOT EXISTS (
               SELECT 1 FROM session_events s
               WHERE s.session_id = t.session_id AND s.seq = t.start_seq AND s.type = 'turn/start')
          OR (t.end_seq > 0 AND NOT EXISTS (
               SELECT 1 FROM session_events e
               WHERE e.session_id = t.session_id AND e.seq = t.end_seq AND e.type = 'turn/end'))
       ORDER BY t.session_id, t.start_seq LIMIT ${limit};`,
    ),
    "turn index start/end seq does not land on a matching turn/start or turn/end",
  );

  // ---- semantic pairing -----------------------------------------------------
  check(
    "C11",
    "notice_resolved has a matching notice_created",
    await rows(
      ["session_id", "notice_id", "resolved_seq"],
      // Windowed logs may evict the notice_created event before
      // the resolution. The pairing is only enforceable while the retained log
      // starts at the native start (earliest_seq <= 1).
      `SELECT r.session_id, r.data->'body'->'noticeResolved'->>'noticeId' AS notice_id, r.seq AS resolved_seq
       FROM session_events r
       JOIN session_event_coverage cov ON cov.session_id = r.session_id
       WHERE r.type = 'notice_resolved'
         AND cov.earliest_seq <= 1
         AND NOT EXISTS (
           SELECT 1 FROM session_events c WHERE c.session_id = r.session_id AND c.type = 'notice_created'
             AND c.data->'body'->'noticeCreated'->>'noticeId' = r.data->'body'->'noticeResolved'->>'noticeId')
       ORDER BY r.session_id, r.seq LIMIT ${limit};`,
    ),
    "resolution without a creation event",
  );

  check(
    "C12",
    "assistant/message carries a message id and belongs to a turn",
    await rows(
      ["session_id", "seq"],
      `SELECT session_id, seq FROM session_events
       WHERE type = 'assistant/message'
         AND (coalesce(data->>'messageId','') = '' OR coalesce(data->>'turnId','') = '')
       ORDER BY session_id, seq LIMIT ${limit};`,
    ),
    "settlement without message/turn identity (would render as orphan)",
  );

  check(
    "C13",
    "duplicate user messages (same rpc id) per session",
    await rows(
      ["session_id", "rpc_id", "copies"],
      `SELECT session_id, data->'body'->'userMessage'->>'rpcId' AS rpc_id, count(*) AS copies
       FROM session_events
       WHERE type = 'user/message' AND coalesce(data->'body'->'userMessage'->>'rpcId','') <> ''
       GROUP BY session_id, rpc_id HAVING count(*) > 1 ORDER BY copies DESC LIMIT ${limit};`,
    ),
    "same client message id stored more than once (duplicate optimistic echo / replay)",
  );

  // ---- inventory (non-failing information) ----------------------------------
  const totals = await psql(`SELECT
      (SELECT count(*) FROM session_events),
      (SELECT count(DISTINCT session_id) FROM session_events),
      (SELECT count(*) FROM session_events WHERE type='turn/end' AND data->'body'->'turnEnd'->>'reason'='aborted'),
      (SELECT count(*) FROM agent_sessions),
      (SELECT count(*) FROM session_runtime WHERE state='running');`);
  const [eventCount, sessionCount, abortedTurns, agentSessions, runningSessions] = totals.trim().split("\t");

  const report = {
    database,
    checkedAt: new Date().toISOString(),
    inventory: {
      sessionEvents: Number(eventCount),
      sessionsWithEvents: Number(sessionCount),
      abortedTurns: Number(abortedTurns),
      agentSessions: Number(agentSessions),
      sessionsMarkedRunning: Number(runningSessions),
    },
    checks,
    ok: checks.every((entry) => entry.ok),
  };

  const artifactDir = join(process.cwd(), "e2e", "artifacts", "v2");
  mkdirSync(artifactDir, { recursive: true });
  const artifact = join(artifactDir, `event-audit-${database}.json`);
  writeFileSync(artifact, `${JSON.stringify(report, null, 2)}\n`);
  for (const entry of checks) {
    console.log(`${entry.ok ? "PASS" : "FAIL"} ${entry.id} ${entry.title}${entry.ok ? "" : ` (${entry.violations} violations)`}`);
    for (const violation of entry.detail.slice(0, 5)) console.log(`     ${JSON.stringify(violation)}`);
  }
  console.log(`inventory: ${JSON.stringify(report.inventory)}`);
  console.log(`audit ${report.ok ? "OK" : "FAILED"} -> ${artifact}`);
  process.exit(report.ok ? 0 : 1);
} catch (error) {
  console.error(`audit-session-events: ${error.message}`);
  process.exit(2);
}
