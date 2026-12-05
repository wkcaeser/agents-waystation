#!/usr/bin/env bash
# One-command self-hosted deployment: write a local .env with a random secret,
# build the image and start PostgreSQL/Redis/Waystation with Docker Compose.
set -euo pipefail
cd "$(dirname "$0")/.."

PORT="${WAYSTATION_PORT:-8080}"
[ -f .env ] || touch .env
chmod 600 .env
secret="$(grep -E '^WAYSTATION_SECRET=' .env 2>/dev/null | head -n1 | cut -d= -f2- || true)"
if [ -z "$secret" ] || [ "$secret" = "change-me-to-a-random-32-char-secret" ] || [ "${#secret}" -lt 32 ]; then
  secret="$(openssl rand -hex 32 2>/dev/null || head -c 32 /dev/urandom | od -An -tx1 | tr -d ' \n')"
  if grep -qE '^WAYSTATION_SECRET=' .env; then
    sed -i.bak "s|^WAYSTATION_SECRET=.*|WAYSTATION_SECRET=${secret}|" .env && rm -f .env.bak
  else
    printf 'WAYSTATION_SECRET=%s\n' "$secret" >> .env
  fi
  echo "[quickstart] generated a random WAYSTATION_SECRET in .env"
fi
if ! grep -qE '^WAYSTATION_ENV=' .env; then printf 'WAYSTATION_ENV=production\n' >> .env; fi
if ! grep -qE '^WAYSTATION_PUBLIC_URL=' .env; then printf 'WAYSTATION_PUBLIC_URL=http://127.0.0.1:%s\n' "$PORT" >> .env; fi
if ! grep -qE '^WAYSTATION_REQUIRE_EMAIL_VERIFICATION=' .env; then printf 'WAYSTATION_REQUIRE_EMAIL_VERIFICATION=false\n' >> .env; fi
echo "[quickstart] using .env (mode 600); edit it before exposing this server publicly"

docker compose -f deploy/compose.yml --env-file .env up -d --build

# Each rebuild leaves BuildKit cache + dangling images behind; keep them bounded
# so repeated deploys cannot fill the host disk (set PRUNE_AFTER_BUILD=0 to skip).
if [ "${PRUNE_AFTER_BUILD:-1}" != "0" ] && [ -x ./deploy/prune-storage.sh ]; then
  ./deploy/prune-storage.sh || echo "[quickstart] prune skipped (non-fatal)" >&2
fi

echo "[quickstart] waiting for http://127.0.0.1:${PORT}/readyz ..."
for _ in $(seq 1 60); do
  if curl -fsS "http://127.0.0.1:${PORT}/readyz" >/dev/null 2>&1; then
    echo "[quickstart] server is ready: http://127.0.0.1:${PORT}"
    echo "[quickstart] open http://127.0.0.1:${PORT}, register the first account,"
    echo "              then use '+ Connect' in the Hosts panel to get a pairing code and run:"
    echo "              waystation-connector run --server http://127.0.0.1:${PORT} --pair-code <code>"
    exit 0
  fi
  sleep 2
done
echo "[quickstart] server did not become ready; run: docker compose -f deploy/compose.yml --env-file .env logs waystation" >&2
exit 1
