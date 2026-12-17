#!/usr/bin/env bash
# Isolated integration test stack (Conversation Event Protocol v2 only).
#
#   ./scripts/e2e-stack.sh up        # build if needed, start mock LLM + Server 18082 + Connector + DSH Web 3082
#
# The connector is Conversation-Event-Protocol-v2-only: it has no --protocol /
# WAYSTATION_PROTOCOL switch, so nothing here passes one.
#   ./scripts/e2e-stack.sh down      # stop only the processes this script started
#   ./scripts/e2e-stack.sh status    # ports, pids, readiness, harness/session counts
#   ./scripts/e2e-stack.sh reset     # down + drop the E2E database + wipe isolated state
#   ./scripts/e2e-stack.sh web-url   # print the DSH Web URL (contains a launch token; never log it)
#   ./scripts/e2e-stack.sh env       # print shell exports for the Playwright run (no secrets)
#
# Uses only the isolated test database/Redis DB and ports listed above.
#
# Runtime root: $E2E_RUNTIME_DIR (default /tmp/waystation-e2e)
set -euo pipefail

REPO="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
R="${E2E_RUNTIME_DIR:-/tmp/waystation-e2e}"
BASE="http://127.0.0.1:18082"
PORT=18082
MOCK_PORT=18090
DSH_PORT=3082
DSH2_PORT=3083
DB_NAME="waystation_v1"
DB_URL="postgresql://waystation:waystation_dev_password@127.0.0.1:55432/${DB_NAME}?sslmode=disable"
REDIS_URL="redis://127.0.0.1:56379/2"
REDIS_DB=2
SECRET="v1-e2e-secret-0123456789-0123456789-0123456789"
DSH_PROFILE="webtest"
SRC_DSH_HOME="${SRC_DSH_HOME:-$HOME/.dsh}"
SRC_CODEX_HOME="${SRC_CODEX_HOME:-$HOME/.codex}"
SRC_CLAUDE_HOME="${SRC_CLAUDE_HOME:-$HOME/.claude}"
WEB_DIR="${E2E_WEB_DIR:-$REPO/src/apps/client/dist}"

export PATH="$HOME/.local/node24/bin:$HOME/.local/bin:$PATH"

LOG_DIR="$R/logs"
RUN_DIR="$R/run"
STATE_DIR="$R/state"
MOCK_LOG="$LOG_DIR/mock-llm.jsonl"
SERVER_LOG="$LOG_DIR/server.log"
CONNECTOR_LOG="$LOG_DIR/connector.log"
DSH_LOG="$LOG_DIR/dsh-3082.log"
DSH2_LOG="$LOG_DIR/dsh-3083.log"

# Docker may need sudo on a host that does not put the user in the docker
# group. Containers created by Compose are named <project>-<service>-<n>, so
# resolve the postgres/redis service containers instead of assuming a project.
DOCKER=(docker)
if ! docker info >/dev/null 2>&1; then DOCKER=(sudo -n docker); fi
service_container() {
  local service="$1" port="$2" names by_port
  names="$("${DOCKER[@]}" ps --filter "label=com.docker.compose.service=$service" --format '{{.Names}}\t{{.Ports}}' 2>/dev/null)"
  # Prefer the container that publishes the ports DB_URL/REDIS_URL point at.
  by_port="$(printf '%s\n' "$names" | awk -v p=":${port}->" 'index($0, p) { print $1; exit }')"
  if [[ -n "$by_port" ]]; then printf '%s\n' "$by_port"; else printf '%s\n' "$names" | head -n1 | cut -f1; fi
}
DB_CONTAINER="${E2E_DB_CONTAINER:-$(service_container postgres 55432)}"
REDIS_CONTAINER="${E2E_REDIS_CONTAINER:-$(service_container redis 56379)}"

say() { printf '%s\n' "$*"; }
fail() { printf 'e2e-stack: %s\n' "$*" >&2; exit 1; }

pid_file() { printf '%s/%s.pid' "$RUN_DIR" "$1"; }

# A pid file surviving a reboot may name an unrelated recycled pid. Every
# liveness check validates the command line before saying "running".
pid_marker() {
  case "$1" in
    mock) echo 'mock-llm/server.mjs' ;;
    server) echo 'waystation-server' ;;
    connector) echo 'waystation-connector' ;;
    dsh-3082) echo '--port 3082' ;;
    dsh-3083) echo '--port 3083' ;;
    *) echo '' ;;
  esac
}
cmdline_of() { tr '\0' ' ' < "/proc/$1/cmdline" 2>/dev/null || true; }

alive() {
  local name="$1" file pid marker
  file="$(pid_file "$name")"
  [[ -f "$file" ]] || return 1
  pid="$(cat "$file" 2>/dev/null || true)"
  [[ "$pid" =~ ^[0-9]+$ ]] || { rm -f "$file"; return 1; }
  if ! kill -0 "$pid" 2>/dev/null; then rm -f "$file"; return 1; fi
  marker="$(pid_marker "$name")"
  if [[ -n "$marker" ]] && ! cmdline_of "$pid" | grep -qF -- "$marker"; then
    # Stale pid file (pid reused after a reboot); never signal the stranger.
    rm -f "$file"
    return 1
  fi
  return 0
}

wait_http() {
  local url="$1" seconds="${2:-60}" what="${3:-$1}"
  local i
  for ((i = 0; i < seconds; i++)); do
    if curl -fsS -o /dev/null --max-time 2 "$url" 2>/dev/null; then return 0; fi
    sleep 1
  done
  fail "timed out waiting for ${what} (${url})"
}

port_free() {
  local port="$1"
  ! ss -ltn 2>/dev/null | awk '{print $4}' | grep -qE "[:.]${port}$"
}

require_port() {
  local port="$1" what="$2"
  port_free "$port" || fail "port ${port} (${what}) is already in use; refusing to touch it"
}

mkdirs() {
  mkdir -p "$R"/{bin,assets,work,logs,run,state,connector-v1,codex-v1,claude-v1,dsh-home,dsh-home-2}
  chmod 700 "$LOG_DIR" "$RUN_DIR" "$STATE_DIR" 2>/dev/null || true
}

# PostgreSQL/Redis are production-managed Docker containers. This script only
# waits for them; it never starts, stops, or reconfigures them.
wait_docker_deps() {
  local i
  [[ -n "$DB_CONTAINER" && -n "$REDIS_CONTAINER" ]] || fail \
    "no compose postgres/redis container found; start them with 'make db-up' or 'make docker-up', or set E2E_DB_CONTAINER / E2E_REDIS_CONTAINER"
  for ((i = 0; i < 60; i++)); do
    if "${DOCKER[@]}" exec "$DB_CONTAINER" pg_isready -U waystation -d postgres >/dev/null 2>&1 \
       && "${DOCKER[@]}" exec "$REDIS_CONTAINER" redis-cli -n "$REDIS_DB" ping 2>/dev/null | grep -q PONG; then
      return 0
    fi
    sleep 1
  done
  fail "$DB_CONTAINER / $REDIS_CONTAINER are not ready; this script will not manage them"
}

ensure_dsh_profile() {
  local home="$1"
  local dir="$home/profiles/$DSH_PROFILE"
  mkdir -p "$dir"
  local bundles
  if [[ "$DSH_PROFILE" == "headless" ]]; then
    bundles='"@deepseek-ai/dsh-base", "@deepseek-ai/dsh-headless"'
  else
    bundles='"@deepseek-ai/dsh-base", "@deepseek-ai/dsh-web-app"'
  fi
  cat > "$dir/package.json" <<JSON
{
  "name": "dsh-profile-${DSH_PROFILE}",
  "private": true,
  "dependencies": {},
  "dsh": { "profile": { "bundles": [${bundles}] } }
}
JSON
  printf '[]\n' > "$dir/cordis.yml"
  cat > "$dir/cordis.patch.yml" <<'YAML'
# QA-managed profile: stock DSH shell, DeepSeek Messages pointed at the mock
# LLM, workspace-write + approval=ask so approve can actually be exercised.
- id: permission
  name: "@deepseek-ai/dsh-permission-presets"
  config:
    presets:
      read-only:
        sandbox: read-only
        approval: ask
      workspace-write:
        sandbox: workspace-write
        approval: ask
      danger-full-access:
        sandbox: danger-full-access
        approval: never
    defaultPreset: workspace-write
- id: llm-deepseek
  name: "@deepseek-ai/dsh-llm-deepseek-api-key"
  config: {}
- id: agent-default-model
  name: "@deepseek-ai/dsh-agent-default-model"
  config:
    provider: deepseek-official
    model: deepseek-flash
    reasoningEffort: low
YAML
  if [[ "$DSH_PROFILE" == "webtest" ]]; then
    ln -sfn "$SRC_DSH_HOME/profiles/web/node_modules" "$dir/node_modules"
  else
    ln -sfn "$SRC_DSH_HOME/profiles/headless/node_modules" "$dir/node_modules"
  fi
  mkdir -p "$home/sessions" "$home/storages" "$home/attachments" "$home/skills"
}

ensure_headless_profile() {
  local save="$DSH_PROFILE"
  DSH_PROFILE="headless" ensure_dsh_profile "$1"
  DSH_PROFILE="$save"
}

seed_native_sessions() {
  # Real native history for list/open cells. Copies once; never writes back to
  # the user's real harness homes.
  if ! find "$R/dsh-home/sessions" -mindepth 1 -maxdepth 1 -type d 2>/dev/null | grep -q .; then
    if [[ -d "$SRC_DSH_HOME/sessions/--tmp--" ]]; then
      cp -a "$SRC_DSH_HOME/sessions/--tmp--" "$R/dsh-home/sessions/" || true
    fi
  fi
  if ! find "$R/codex-v1/sessions" -name '*.jsonl' 2>/dev/null | grep -q .; then
    local sample
    sample="$(find "$SRC_CODEX_HOME/sessions" -name '*.jsonl' -printf '%s %p\n' 2>/dev/null | sort -n | sed -n '1p' | cut -d' ' -f2-)"
    if [[ -n "$sample" ]]; then
      local rel
      rel="${sample#"$SRC_CODEX_HOME"/}"
      mkdir -p "$R/codex-v1/$(dirname "$rel")"
      cp -a "$sample" "$R/codex-v1/$rel"
    fi
  fi
  if ! find "$R/claude-v1/projects" -name '*.jsonl' 2>/dev/null | grep -q .; then
    local sample
    sample="$(find "$SRC_CLAUDE_HOME/projects" -name '*.jsonl' -printf '%s %p\n' 2>/dev/null | sort -n | sed -n '1p' | cut -d' ' -f2-)"
    if [[ -n "$sample" ]]; then
      local rel
      rel="${sample#"$SRC_CLAUDE_HOME"/}"
      mkdir -p "$R/claude-v1/$(dirname "$rel")"
      cp -a "$sample" "$R/claude-v1/$rel"
    fi
  fi
}

write_codex_config() {
  cat > "$R/codex-v1/config.toml" <<'TOML'
# QA-managed isolated Codex home. The model is the deterministic mock LLM;
# the codex process itself, its app-server and its JSONL sessions are real.
model = "waystation-mock"
model_provider = "waystation-mock"
approval_policy = "on-request"
sandbox_mode = "workspace-write"
disable_response_storage = true
suppress_unstable_features_warning = true

[model_providers.waystation-mock]
name = "Waystation Mock"
base_url = "http://127.0.0.1:18090/v1"
env_key = "WAYSTATION_MOCK_KEY"
wire_api = "responses"
TOML
}

build_binaries() {
  local need=0
  [[ -x "$R/bin/waystation-server" ]] || need=1
  [[ -x "$R/bin/waystation-connector" ]] || need=1
  [[ "${E2E_STACK_REBUILD:-0}" == "1" ]] && need=1
  if (( ! need )); then
    # Reusing binaries built from older Go sources silently tests a stale
    # server/connector (for example a connector that predates a DSH protocol
    # fix). Rebuild whenever the working tree has newer server, connector or
    # protocol sources than the cached binaries.
    local oldest="$R/bin/waystation-server"
    [[ "$R/bin/waystation-connector" -ot "$oldest" ]] && oldest="$R/bin/waystation-connector"
    if [[ -n "$(find "$REPO/src/services" "$REPO/src/packages/protocol" \
        "$REPO/go.work" "$REPO/go.work.sum" -type f -newer "$oldest" -print -quit 2>/dev/null)" ]]; then
      need=1
      say "binaries: Go sources newer than $R/bin; rebuilding"
    fi
  fi
  ((need)) || { say "binaries: reusing $R/bin"; return; }
  [[ -f "$REPO/go.work" ]] || fail "go.work missing in $REPO"
  say "build: server"
  ( cd "$REPO" && go build -trimpath -o "$R/bin/waystation-server" ./src/services/server/cmd/waystation-server )
  say "build: connector"
  ( cd "$REPO" && go build -trimpath -o "$R/bin/waystation-connector" ./src/services/connector/cmd/waystation-connector )
}

db_ensure() {
  local exists
  exists="$("${DOCKER[@]}" exec "$DB_CONTAINER" psql -U waystation -d postgres -tAc "SELECT 1 FROM pg_database WHERE datname='${DB_NAME}'" 2>/dev/null || true)"
  if [[ "$exists" != "1" ]]; then
    say "db: creating ${DB_NAME}"
    "${DOCKER[@]}" exec "$DB_CONTAINER" psql -U waystation -d postgres -v ON_ERROR_STOP=1 \
      -c "CREATE DATABASE ${DB_NAME}" >/dev/null
  fi
}

db_drop() {
  say "db: dropping ${DB_NAME} (E2E-only database)"
  "${DOCKER[@]}" exec "$DB_CONTAINER" psql -U waystation -d postgres -v ON_ERROR_STOP=1 \
    -c "DROP DATABASE IF EXISTS ${DB_NAME} WITH (FORCE)" >/dev/null
}

start_mock() {
  if alive mock; then say "mock: already running"; return; fi
  rm -f "$MOCK_LOG"
  ( umask 077; : > "$MOCK_LOG" )
  ( umask 077; nohup node "$REPO/e2e/mock-llm/server.mjs" \
      --port "$MOCK_PORT" --chunks "${E2E_MOCK_CHUNKS:-8}" --delay-ms "${E2E_MOCK_DELAY_MS:-120}" \
      --log "$MOCK_LOG" >"$LOG_DIR/mock-llm.out" 2>&1 & echo $! > "$(pid_file mock)" )
  wait_http "http://127.0.0.1:${MOCK_PORT}/healthz" 20 "mock LLM"
  chmod 600 "$LOG_DIR/mock-llm.out" 2>/dev/null || true
  say "mock: up on :${MOCK_PORT}"
}

start_server() {
  if alive server; then say "server: already running"; return; fi
  : > "$SERVER_LOG"
  # Seeded fixtures carry fixed historical timestamps; disable the idle-log GC
  # so the server's 30 s startup pass does not drop them during the suite.
  ( umask 077; env \
      WAYSTATION_ENV=development \
      WAYSTATION_PUBLIC_URL="$BASE" \
      WAYSTATION_HOST=127.0.0.1 \
      WAYSTATION_PORT="$PORT" \
      WAYSTATION_DB_URL="$DB_URL" \
      WAYSTATION_REDIS_URL="$REDIS_URL" \
      WAYSTATION_SECRET="$SECRET" \
      WAYSTATION_SMTP_URL="" \
      WAYSTATION_REQUIRE_EMAIL_VERIFICATION=true \
      WAYSTATION_ASSET_DIR="$R/assets" \
      WAYSTATION_WEB_DIR="$WEB_DIR" \
      WAYSTATION_EVENT_IDLE_RETENTION=0 \
      WAYSTATION_RATE_LIMIT_ENABLED=false \
      WAYSTATION_HOST_QUEUE=1 \
      WAYSTATION_LOG_LEVEL=debug \
      nohup "$R/bin/waystation-server" >"$SERVER_LOG" 2>&1 & echo $! > "$(pid_file server)" )
  wait_http "http://127.0.0.1:${PORT}/readyz" 60 "Server /readyz"
  chmod 600 "$SERVER_LOG" 2>/dev/null || true
  say "server: up on ${BASE} (db ${DB_NAME}, redis db 2, web ${WEB_DIR})"
}

auth_stack() {
  if [[ -f "$STATE_DIR/account.json" && "${E2E_STACK_REAUTH:-0}" != "1" ]] \
     && E2E_STATE_FILE="$STATE_DIR/account.json" E2E_BASE_URL="$BASE" \
        node "$REPO/e2e/lib/stack-probe.mjs" status >/dev/null 2>&1; then
    say "auth: reusing existing test account state"
    return
  fi
  say "auth: register/verify/login + pairing code"
  node "$REPO/e2e/lib/stack-auth.mjs" --base "$BASE" --log "$SERVER_LOG" --out "$STATE_DIR/account.json" >/dev/null
  chmod 600 "$STATE_DIR/account.json"
}

start_connector() {
  if alive connector; then say "connector: already running"; return; fi
  local pair="" pair_args=()
  local acp_args=()
  if [[ -n "${WAYSTATION_E2E_ACP_CONFIG:-}" ]]; then
    acp_args=(--acp-config "$WAYSTATION_E2E_ACP_CONFIG")
  fi
  if ! grep -qs '"token"' "$R/connector-v1/state.json" 2>/dev/null; then
    pair="$(node -e 'const s=require(process.argv[1]); process.stdout.write(s.pairingCode)' "$STATE_DIR/account.json")"
    pair_args=(--pair-code "$pair")
  fi
  : > "$CONNECTOR_LOG"
  ( umask 077; env -u OPENCODE_API_KEY \
      WAYSTATION_MOCK_KEY=mock-key \
      WAYSTATION_MOCK_HARNESS="${WAYSTATION_MOCK_HARNESS:-0}" \
      WAYSTATION_MOCK_STEER="${WAYSTATION_MOCK_STEER:-1}" \
      WAYSTATION_MOCK_SLOW_MS="${WAYSTATION_MOCK_SLOW_MS:-15000}" \
      WAYSTATION_CLAUDE_MODEL=waystation-mock \
      ANTHROPIC_BASE_URL="http://127.0.0.1:${MOCK_PORT}" \
      ANTHROPIC_AUTH_TOKEN=mock-key \
      ANTHROPIC_API_KEY=mock-key \
      DEEPSEEK_BASE_URL="http://127.0.0.1:${MOCK_PORT}/v1" \
      DEEPSEEK_API_KEY=mock-key \
      WAYSTATION_DSH_WEB_URL="http://127.0.0.1:${DSH_PORT}" \
      WAYSTATION_DSH_WEB_TOKEN_LOG="$DSH_LOG" \
      WAYSTATION_LOG_LEVEL="${WAYSTATION_LOG_LEVEL:-info}" \
      nohup "$R/bin/waystation-connector" run \
        --server "$BASE" \
        "${pair_args[@]}" \
        --state-dir "$R/connector-v1" \
        --host-kind server \
        --workspace-root "$R/work" \
        --codex-home "$R/codex-v1" \
        --claude-home "$R/claude-v1" \
        --dsh-home "$R/dsh-home" \
        "${acp_args[@]}" \
        --interval 5 >"$CONNECTOR_LOG" 2>&1 & echo $! > "$(pid_file connector)" )
  chmod 600 "$CONNECTOR_LOG" 2>/dev/null || true
  say "connector: up, waiting for host + 3 harnesses"
  if ! E2E_STATE_FILE="$STATE_DIR/account.json" E2E_BASE_URL="$BASE" \
       node "$REPO/e2e/lib/stack-probe.mjs" wait-host --timeout 120 --kinds codex,claude,dsh >/dev/null; then
    say "connector: pair token rejected (database was likely recreated); re-pairing once"
    stop_one connector
    rm -rf "$R/connector-v1"
    mkdir -p "$R/connector-v1"
    E2E_STACK_REAUTH=1 auth_stack
    ( umask 077; env -u OPENCODE_API_KEY \
        WAYSTATION_MOCK_KEY=mock-key \
        WAYSTATION_MOCK_HARNESS="${WAYSTATION_MOCK_HARNESS:-0}" \
        WAYSTATION_MOCK_STEER="${WAYSTATION_MOCK_STEER:-1}" \
        WAYSTATION_MOCK_SLOW_MS="${WAYSTATION_MOCK_SLOW_MS:-15000}" \
        WAYSTATION_CLAUDE_MODEL=waystation-mock \
        ANTHROPIC_BASE_URL="http://127.0.0.1:${MOCK_PORT}" \
        ANTHROPIC_AUTH_TOKEN=mock-key \
        ANTHROPIC_API_KEY=mock-key \
        DEEPSEEK_BASE_URL="http://127.0.0.1:${MOCK_PORT}/v1" \
        DEEPSEEK_API_KEY=mock-key \
        WAYSTATION_DSH_WEB_URL="http://127.0.0.1:${DSH_PORT}" \
        WAYSTATION_DSH_WEB_TOKEN_LOG="$DSH_LOG" \
        WAYSTATION_LOG_LEVEL="${WAYSTATION_LOG_LEVEL:-info}" \
        nohup "$R/bin/waystation-connector" run \
          --server "$BASE" \
          --pair-code "$(node -e 'const s=require(process.argv[1]); process.stdout.write(s.pairingCode)' "$STATE_DIR/account.json")" \
          --state-dir "$R/connector-v1" \
          --host-kind server \
          --workspace-root "$R/work" \
          --codex-home "$R/codex-v1" \
          --claude-home "$R/claude-v1" \
          --dsh-home "$R/dsh-home" \
          "${acp_args[@]}" \
          --interval 5 >"$CONNECTOR_LOG" 2>&1 & echo $! > "$(pid_file connector)" )
    if ! E2E_STATE_FILE="$STATE_DIR/account.json" E2E_BASE_URL="$BASE" \
         node "$REPO/e2e/lib/stack-probe.mjs" wait-host --timeout 150 --kinds codex,claude,dsh >/dev/null; then
      tail -40 "$CONNECTOR_LOG" >&2
      fail "connector did not report all three harnesses after re-pairing"
    fi
  fi
  say "connector: online with codex, claude, dsh"
}

start_dsh() {
  local home="$1" port="$2" log="$3" name="$4"
  if alive "$name"; then say "$name: already running"; return; fi
  ensure_dsh_profile "$home"
  ensure_headless_profile "$home"
  : > "$log"
  ( umask 077; env \
      DSH_HOME="$home" \
      DEEPSEEK_BASE_URL="http://127.0.0.1:${MOCK_PORT}/v1" \
      DEEPSEEK_API_KEY=mock-key \
      nohup dsh "$DSH_PROFILE" --host 127.0.0.1 --port "$port" --no-open >"$log" 2>&1 & echo $! > "$(pid_file "$name")" )
  local i
  for ((i = 0; i < 45; i++)); do
    if grep -q 'dsh web: http' "$log" 2>/dev/null; then break; fi
    sleep 1
  done
  grep -q 'dsh web: http' "$log" 2>/dev/null || { tail -20 "$log" >&2; fail "DSH Web did not start on ${port}"; }
  chmod 600 "$log" 2>/dev/null || true
  say "dsh: up on 127.0.0.1:${port} (isolated DSH_HOME=${home}; launch token NOT printed)"
}

cmd_up() {
  mkdirs
  wait_docker_deps
  say "host: $(free -m | awk '/^Mem:/{print "mem available "$7" MiB"}')"

  # The stack can be started by another owner (shared test stack). In that case
  # attach read-only: never start a second server/connector/DSH, never kill the
  # foreign pids, and just report + reuse the account state.
  local shared=0
  if ! alive server && ! port_free "$PORT"; then
    shared=1
    say "attach: a server already owns ${PORT}; shared-stack mode (will not start server/connector)"
  fi
  if ((shared)); then
    [[ -f "$STATE_DIR/account.json" ]] || fail "shared stack on ${PORT} but no test account state at ${STATE_DIR}/account.json"
    if ! alive dsh-3082 && port_free "$DSH_PORT"; then
      start_dsh "$R/dsh-home" "$DSH_PORT" "$DSH_LOG" dsh-3082
    fi
    cmd_status
    return
  fi

  alive mock || require_port "$MOCK_PORT" "mock LLM"
  alive dsh-3082 || require_port "$DSH_PORT" "DSH Web test"
  db_ensure
  start_mock
  build_binaries
  write_codex_config
  ensure_dsh_profile "$R/dsh-home"
  ensure_headless_profile "$R/dsh-home"
  ensure_dsh_profile "$R/dsh-home-2"
  ensure_headless_profile "$R/dsh-home-2"
  # Native history from the operator's real harness homes is opt-in: it makes
  # local debugging nicer but is environment-specific and may contain private
  # session paths, so a clean checkout runs without it.
  if [[ "${E2E_SEED_NATIVE:-0}" == "1" ]]; then
    seed_native_sessions
  fi
  start_server
  auth_stack
  # Start the isolated DSH Web before the connector: the connector's DSH web
  # probe must target :3082 (WAYSTATION_DSH_WEB_URL), never the production
  # :3080 instance.
  start_dsh "$R/dsh-home" "$DSH_PORT" "$DSH_LOG" dsh-3082
  start_connector
  if [[ "${E2E_STACK_SECOND_DSH:-0}" == "1" ]]; then
    start_dsh "$R/dsh-home-2" "$DSH2_PORT" "$DSH2_LOG" dsh-3083
  fi
  cmd_status
}

stop_one() {
  local name="$1" file pid
  file="$(pid_file "$name")"
  [[ -f "$file" ]] || return 0
  pid="$(cat "$file" 2>/dev/null || true)"
  if [[ -n "$pid" ]] && kill -0 "$pid" 2>/dev/null; then
    local marker
    marker="$(pid_marker "$name")"
    if [[ -n "$marker" ]] && ! cmdline_of "$pid" | grep -qF -- "$marker"; then
      say "ignored stale pid file for ${name} (pid ${pid} is not ours)"
      rm -f "$file"
      return 0
    fi
    kill "$pid" 2>/dev/null || true
    for ((i = 0; i < 20; i++)); do kill -0 "$pid" 2>/dev/null || break; sleep 0.5; done
    kill -0 "$pid" 2>/dev/null && kill -9 "$pid" 2>/dev/null || true
    say "stopped: ${name} (${pid})"
  fi
  rm -f "$file"
}

cmd_down() {
  stop_one dsh-3083
  stop_one dsh-3082
  stop_one connector
  stop_one server
  stop_one mock
  say "stack down (DB ${DB_NAME} kept)"
}

cmd_reset() {
  cmd_down
  db_drop
  rm -rf "$R/connector-v1" "$R/codex-v1" "$R/claude-v1" \
    "$R/dsh-home/sessions" "$R/dsh-home/storages" "$R/dsh-home-2/sessions" "$R/dsh-home-2/storages" \
    "$R/state" "$R/logs" "$R/work"
  mkdirs
  say "reset done"
}

cmd_status() {
  local ok=1
  say "== pids =="
  local name
  local mock_ok=0 server_ok=0
  curl -fsS --max-time 2 "http://127.0.0.1:${MOCK_PORT}/healthz" >/dev/null 2>&1 && mock_ok=1
  curl -fsS --max-time 2 "http://127.0.0.1:${PORT}/readyz" >/dev/null 2>&1 && server_ok=1
  for name in mock server connector dsh-3082 dsh-3083; do
    if alive "$name"; then
      say "  ${name}: pid $(cat "$(pid_file "$name")")"
    elif [[ "$name" == "mock" && "$mock_ok" == "1" ]]; then
      say "  mock: up (shared, pid unknown)"
    elif [[ "$name" == "server" && "$server_ok" == "1" ]]; then
      say "  server: up (shared, pid unknown)"
    else
      say "  ${name}: down"
    fi
  done
  say "== http =="
  if curl -fsS --max-time 2 "http://127.0.0.1:${PORT}/readyz" >/dev/null 2>&1; then say "  server /readyz: ok"; else say "  server /readyz: FAIL"; ok=0; fi
  if curl -fsS --max-time 2 "http://127.0.0.1:${MOCK_PORT}/healthz" >/dev/null 2>&1; then say "  mock /healthz: ok"; else say "  mock /healthz: FAIL"; ok=0; fi
  local code
  code="$(curl -s -o /dev/null -w '%{http_code}' --max-time 2 "http://127.0.0.1:${DSH_PORT}/" || true)"
  if [[ "$code" == "401" || "$code" == "200" || "$code" == "303" ]]; then say "  dsh :${DSH_PORT}: http ${code}"; else say "  dsh :${DSH_PORT}: FAIL (${code})"; ok=0; fi
  if [[ -f "$STATE_DIR/account.json" ]]; then
    say "== hosts =="
    if E2E_STATE_FILE="$STATE_DIR/account.json" E2E_BASE_URL="$BASE" node "$REPO/e2e/lib/stack-probe.mjs" status 2>&1 | sed 's/^/  /'; then :; else ok=0; fi
  else
    say "== hosts == (no credentials yet)"
  fi
  [[ "$ok" == "1" ]]
}

cmd_web_url() {
  local log="$DSH_LOG" port="$DSH_PORT"
  [[ "${2:-}" == "2" ]] && { log="$DSH2_LOG"; port="$DSH2_PORT"; }
  local url
  url="$(grep -o "http://127.0.0.1:${port}/?token=[A-Za-z0-9_-]*" "$log" 2>/dev/null | tail -1 || true)"
  [[ -n "$url" ]] || fail "no DSH web URL in ${log}"
  printf '%s\n' "$url"
}

cmd_env() {
  cat <<EOF
export E2E_BASE_URL=${BASE}
export E2E_STATE_FILE=${STATE_DIR}/account.json
export E2E_SERVER_LOG=${SERVER_LOG}
export E2E_CONNECTOR_LOG=${CONNECTOR_LOG}
export E2E_MOCK_LOG=${MOCK_LOG}
export E2E_DSH_PORT=${DSH_PORT}
export E2E_RUNTIME_DIR=${R}
EOF
}

case "${1:-}" in
  up) cmd_up ;;
  down) cmd_down ;;
  status) cmd_status ;;
  reset) cmd_reset ;;
  web-url) cmd_web_url "$@" ;;
  env) cmd_env ;;
  *) fail "usage: $0 up|down|status|reset|web-url|env" ;;
esac
