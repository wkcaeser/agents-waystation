#!/usr/bin/env bash
# One-command Playwright runner for the V2 conversation-event suite.
#
#   ./scripts/e2e-run.sh                     # all e2e/v2 specs
#   ./scripts/e2e-run.sh e2e/v2/flow.spec.ts
#   ./scripts/e2e-run.sh -g "first paint"
#
# Enforces workers=1, retries=0 and a post-run audit (skipped=0). The v2 suite
# seeds its own sessions in global setup. The shared
# stack must already be up (scripts/e2e-stack.sh status); this script never
# starts the server, DSH, connector or mock.
set -uo pipefail

ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
cd "$ROOT"
mkdir -p test-results

if ! curl -fsS --max-time 3 "http://127.0.0.1:18082/readyz" >/dev/null 2>&1; then
  echo "e2e-run: shared stack is not up (18082 /readyz failed)" >&2
  exit 2
fi
free -m | awk '/^Mem:/{printf "e2e-run: mem available %s MiB\n", $7}'

if [[ $# -gt 0 && "${1:0:1}" != "-" ]]; then
  SPEC="$1"
  shift
  ./node_modules/.bin/playwright test "$SPEC" --workers=1 --retries=0 "$@"
else
  ./node_modules/.bin/playwright test --workers=1 --retries=0 "$@"
fi
PLAYWRIGHT_STATUS=$?

node e2e/lib/assert-results.mjs test-results/results.json
AUDIT_STATUS=$?

if [[ $PLAYWRIGHT_STATUS -ne 0 ]]; then
  echo "e2e-run: Playwright failures (exit ${PLAYWRIGHT_STATUS}); see test-results/results.json" >&2
  exit $PLAYWRIGHT_STATUS
fi
exit $AUDIT_STATUS
