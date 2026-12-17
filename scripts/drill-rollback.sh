#!/usr/bin/env bash
# Cutover / rollback drill against the isolated integration test stack (never
# production).
#
#   ./scripts/drill-rollback.sh
#
# Proves the documented flow: back up the test database, verify the v2 write path
# on the "cut over" stack, restore the backup into a scratch database, boot a
# second Server against the restored database and verify it serves the v2
# catalog/session data, then tear the scratch instance down. Writes
# e2e/artifacts/v2/rollback-drill.json and fails when any check fails.
#
# Safety: only touches the test database/scratch database, the test stack on
# :18082 and a temporary server on :18084.
set -euo pipefail

REPO="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
cd "$REPO"
R="${E2E_RUNTIME_DIR:-/tmp/waystation-e2e}"
QA_BASE="${AW_BASE:-http://127.0.0.1:18082}"
DRILL_BASE="http://127.0.0.1:18084"
DRILL_PORT=18084
QA_DB="waystation_v1"
SCRATCH_DB="waystation_v1_drill_restore"
DB_CONTAINER="${E2E_DB_CONTAINER:-waystation-postgres}"
DB_USER="${E2E_DB_USER:-waystation}"
ACCOUNT="${AW_ACCOUNT:-$R/state/account.json}"
ARTIFACT_DIR="$REPO/e2e/artifacts/v2"
BACKUP_DIR="$R/backups"
DRILL_LOG="$R/logs/drill-server.log"
STAMP="$(date +%Y%m%d-%H%M%S)"
BACKUP="$BACKUP_DIR/waystation-v1-$STAMP.sql.gz"
CHECK_FILE="$R/state/drill-checks.tsv"
NFR9_BUDGET_SECONDS=900

say() { printf '%s\n' "$*"; }
fail() { printf 'drill-rollback: %s\n' "$*" >&2; exit 1; }
now_ms() { date +%s%3N; }

psql_qa() { sudo -n docker exec -i "$DB_CONTAINER" psql -v ON_ERROR_STOP=1 -q -At -U "$DB_USER" -d "$1" "${@:2}"; }

DRILL_SERVER_PID=""
cleanup() {
  if [[ -n "$DRILL_SERVER_PID" ]] && kill -0 "$DRILL_SERVER_PID" 2>/dev/null; then
    kill "$DRILL_SERVER_PID" 2>/dev/null || true
    wait "$DRILL_SERVER_PID" 2>/dev/null || true
  fi
}
trap cleanup EXIT

mkdir -p "$ARTIFACT_DIR" "$BACKUP_DIR" "$R/state"
: >"$CHECK_FILE"
"$REPO/scripts/e2e-stack.sh" status >/dev/null 2>&1 || fail "isolated stack is not healthy; run scripts/e2e-stack.sh reset && up"
curl -fsS --max-time 3 "$QA_BASE/readyz" >/dev/null || fail "QA server /readyz is not ready on $QA_BASE"

started_all=$(now_ms)
check() {
  local name="$1" ok="$2" detail="${3:-}"
  printf '%s\t%s\t%s\n' "$name" "$ok" "$detail" >>"$CHECK_FILE"
  say "check: $name = $ok${detail:+ ($detail)}"
  [[ "$ok" == "true" ]] || fail "check failed: $name $detail"
}

# ---- 1. backup (the step the runbook requires before the 018 DROP) --------
backup_start=$(now_ms)
sudo -n docker exec -i "$DB_CONTAINER" pg_dump -U "$DB_USER" --no-owner --no-privileges "$QA_DB" | gzip -9 >"$BACKUP" || fail "pg_dump failed"
backup_ms=$(( $(now_ms) - backup_start ))
backup_bytes=$(stat -c %s "$BACKUP")
check "database_backup" "$([[ "$backup_bytes" -gt 0 ]] && echo true || echo false)" "${backup_bytes} bytes in ${backup_ms} ms"

# Row counts at dump time; the live stack keeps ingesting while the drill runs,
# so the restored database is compared against this snapshot, not the live head.
events_qa=$(psql_qa "$QA_DB" -c "SELECT count(*) FROM session_events;")
sessions_qa=$(psql_qa "$QA_DB" -c "SELECT count(*) FROM agent_sessions;")
check "source_row_counts" "$([[ "$events_qa" -gt 0 && "$sessions_qa" -gt 0 ]] && echo true || echo false)" "events=$events_qa sessions=$sessions_qa"

# ---- 2. post-cutover verification on the live v2 stack -------------------
probe_start=$(now_ms)
if ! probe_output=$(go run ./src/services/server/cmd/v2probe -write 2>&1); then
  fail "v2probe -write failed: ${probe_output:0:800}"
fi
probe_ms=$(( $(now_ms) - probe_start ))
check "v2_write_path" "true" "v2probe -write (send/approval/interrupt) in ${probe_ms} ms"

# ---- 3. rollback: restore the backup into a scratch database -------------
restore_start=$(now_ms)
psql_qa postgres -c "DROP DATABASE IF EXISTS $SCRATCH_DB WITH (FORCE);" >/dev/null
psql_qa postgres -c "CREATE DATABASE $SCRATCH_DB;" >/dev/null
gunzip -c "$BACKUP" | sudo -n docker exec -i "$DB_CONTAINER" psql -v ON_ERROR_STOP=1 -q -U "$DB_USER" -d "$SCRATCH_DB" >/dev/null || fail "restore into $SCRATCH_DB failed"
restore_ms=$(( $(now_ms) - restore_start ))
events_scratch=$(psql_qa "$SCRATCH_DB" -c "SELECT count(*) FROM session_events;")
sessions_scratch=$(psql_qa "$SCRATCH_DB" -c "SELECT count(*) FROM agent_sessions;")
check "restored_row_counts" "$([[ "$events_scratch" == "$events_qa" && "$sessions_scratch" == "$sessions_qa" ]] && echo true || echo false)" "events=$events_scratch sessions=$sessions_scratch"

# ---- 4. boot a Server against the restored DB and verify it serves v2 ----
[[ -x "$R/bin/waystation-server" ]] || ( go build -trimpath -o "$R/bin/waystation-server" ./src/services/server/cmd/waystation-server )
ready_start=$(now_ms)
secret=$(head -c 64 /dev/urandom | base64 | tr -dc 'A-Za-z0-9' | head -c 48)
( umask 077
  WAYSTATION_ENV=development \
  WAYSTATION_PORT="$DRILL_PORT" \
  WAYSTATION_DB_URL="postgresql://$DB_USER:waystation_dev_password@127.0.0.1:55432/$SCRATCH_DB?sslmode=disable" \
  WAYSTATION_PUBLIC_URL="$DRILL_BASE" \
  WAYSTATION_SECRET="$secret" \
  WAYSTATION_RATE_LIMIT_ENABLED=0 \
  nohup "$R/bin/waystation-server" >"$DRILL_LOG" 2>&1 & echo $! >"$R/run/drill-server.pid" )
DRILL_SERVER_PID=$(cat "$R/run/drill-server.pid")
for _ in $(seq 1 60); do
  if curl -fsS --max-time 2 "$DRILL_BASE/readyz" >/dev/null 2>&1; then break; fi
  sleep 1
done
curl -fsS --max-time 3 "$DRILL_BASE/readyz" >/dev/null || fail "drill server did not become ready (see $DRILL_LOG)"
ready_ms=$(( $(now_ms) - ready_start ))
meta=$(curl -fsS --max-time 5 "$DRILL_BASE/api/v1/meta")
check "restored_server_ready" "true" "/readyz in ${ready_ms} ms"
check "restored_server_protocol" "$(grep -q '"protocolVersion":"v2"' <<<"$meta" && echo true || echo false)" "meta protocolVersion v2"

COOKIES="$R/state/drill-cookies.txt"
rm -f "$COOKIES"
login_body=$(DRILL_STAMP="$STAMP" python3 - "$ACCOUNT" <<'PY'
import json, os, sys
account = json.load(open(sys.argv[1]))
print(json.dumps({
    "email": account["email"],
    "password": account["password"],
    "deviceId": "drill-" + os.environ["DRILL_STAMP"],
    "deviceName": "drill",
    "platform": "web",
}))
PY
)
login=$(curl -fsS --max-time 5 -c "$COOKIES" -H 'content-type: application/json' -d "$login_body" "$DRILL_BASE/api/v1/auth/login") || fail "login against the restored server failed"
sessions_restored=$(curl -fsS --max-time 5 -b "$COOKIES" "$DRILL_BASE/api/v1/sessions" | python3 -c 'import json,sys; print(len(json.load(sys.stdin).get("sessions") or []))')
check "restored_login" "$(grep -q '"id"' <<<"$login" && echo true || echo false)" "test account login ok"
check "restored_session_catalog" "$([[ "$sessions_restored" -gt 0 ]] && echo true || echo false)" "sessions=$sessions_restored"

cleanup
DRILL_SERVER_PID=""

# ---- 5. measure the documented rollback window (budget: <= 15 min) -------
total_ms=$(( $(now_ms) - started_all ))
rollback_ms=$(( restore_ms + ready_ms ))
check "rollback_window_under_15m" "$([[ "$rollback_ms" -le $((NFR9_BUDGET_SECONDS * 1000)) ]] && echo true || echo false)" "${rollback_ms} ms"

psql_qa postgres -c "DROP DATABASE IF EXISTS $SCRATCH_DB WITH (FORCE);" >/dev/null
rm -f "$COOKIES"

DRILL_ARTIFACT="$ARTIFACT_DIR/rollback-drill.json" \
DRILL_BACKUP="$BACKUP" DRILL_BACKUP_BYTES="$backup_bytes" \
DRILL_BACKUP_MS="$backup_ms" DRILL_RESTORE_MS="$restore_ms" DRILL_READY_MS="$ready_ms" \
DRILL_EVENTS_QA="$events_qa" DRILL_SESSIONS_QA="$sessions_qa" \
DRILL_EVENTS_RESTORED="$events_scratch" DRILL_SESSIONS_RESTORED="$sessions_scratch" \
DRILL_PROBE_MS="$probe_ms" DRILL_ROLLBACK_MS="$rollback_ms" \
DRILL_TOTAL_MS="$total_ms" DRILL_STARTED_ALL="$started_all" \
DRILL_QA_BASE="$QA_BASE" DRILL_BASE_URL="$DRILL_BASE" \
DRILL_SCRATCH_DB="$SCRATCH_DB" DRILL_BUDGET_MS=$((NFR9_BUDGET_SECONDS * 1000)) \
python3 - "$CHECK_FILE" <<'PY'
import json, os, sys, time
checks = []
for line in open(sys.argv[1]):
    parts = line.rstrip("\n").split("\t")
    if not parts or not parts[0]:
        continue
    checks.append({"name": parts[0], "ok": parts[1] == "true", "detail": parts[2] if len(parts) > 2 else ""})
env = os.environ
payload = {
    "startedAt": time.strftime("%Y-%m-%dT%H:%M:%SZ", time.gmtime(int(env["DRILL_STARTED_ALL"]) / 1000)),
    "finishedAt": time.strftime("%Y-%m-%dT%H:%M:%SZ", time.gmtime()),
    "qaBase": env["DRILL_QA_BASE"],
    "drillBase": env["DRILL_BASE_URL"],
    "backup": {"path": env["DRILL_BACKUP"], "bytes": int(env["DRILL_BACKUP_BYTES"]), "dumpMs": int(env["DRILL_BACKUP_MS"])},
    "restore": {"scratchDatabase": env["DRILL_SCRATCH_DB"], "restoreMs": int(env["DRILL_RESTORE_MS"]), "readyMs": int(env["DRILL_READY_MS"])},
    "source": {"events": int(env["DRILL_EVENTS_QA"]), "sessions": int(env["DRILL_SESSIONS_QA"])},
    "restored": {"events": int(env["DRILL_EVENTS_RESTORED"]), "sessions": int(env["DRILL_SESSIONS_RESTORED"])},
    "v2ProbeWriteMs": int(env["DRILL_PROBE_MS"]),
    "rollbackWindowMs": int(env["DRILL_ROLLBACK_MS"]),
    "rollbackBudgetMs": int(env["DRILL_BUDGET_MS"]),
    "totalDrillMs": int(env["DRILL_TOTAL_MS"]),
    "checks": checks,
    "ok": all(item["ok"] for item in checks),
}
with open(env["DRILL_ARTIFACT"], "w") as handle:
    json.dump(payload, handle, indent=2)
    handle.write("\n")
print(json.dumps({"ok": payload["ok"], "backupMs": payload["backup"]["dumpMs"], "restoreMs": payload["restore"]["restoreMs"], "readyMs": payload["restore"]["readyMs"], "rollbackWindowMs": payload["rollbackWindowMs"]}))
PY

say "drill-rollback: OK (artifact $ARTIFACT_DIR/rollback-drill.json)"
