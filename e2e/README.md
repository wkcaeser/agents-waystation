# Integration tests

The Playwright suite under `e2e/v2` exercises the real Server, a real Connector
and the built web client in a browser. It is not a unit-test harness: the stack
uses a deterministic mock harness and a mock LLM so turns are reproducible,
while authentication, WebSocket transport, event folding and HTTP routes are the
production code paths.

The suite does not start or stop the stack itself. `scripts/e2e-stack.sh` owns
the processes, and the tests only talk to them.

The full suite is **not part of pull-request CI**. The manual
`.github/workflows/e2e.yml` workflow runs it with `workflow_dispatch` on the
self-hosted runner labeled `waystation-e2e`, either for a focused `specs` list
(default) or the complete suite (`full: true`). That runner needs Docker with
Compose, Node/pnpm, Go, the `codex` and `claude` CLIs, and an installed
DeepSeek Harness with initialized `profiles/web` and `profiles/headless`
`node_modules`. Public CI runs the offline client boot audit
(`scripts/aw-boot-audit.mjs`) against a mock API instead; that does not replace
this suite.

## Prerequisites

- Go, Node.js 22+, pnpm and the Playwright Chromium browser installed
  (`pnpm exec playwright install chromium`).
- Docker with the PostgreSQL and Redis containers used by the development or
  production Compose stack. `make db-up` starts the development pair on
  `127.0.0.1:55432` and `127.0.0.1:56379`.
- Free ports `18082` (Server), `18090` (mock LLM) and `3082` (isolated DSH Web).
  The stack refuses to start when one is already in use.

The stack never creates, starts or stops PostgreSQL/Redis. It looks for the
Compose `postgres` and `redis` services and talks to the database named
`waystation_v1`; set `E2E_DB_CONTAINER` / `E2E_REDIS_CONTAINER` when the
containers have other names.

## Run the suite

```bash
pnpm install --frozen-lockfile
pnpm --filter @waystation/client build
make db-up

./scripts/e2e-stack.sh reset
WAYSTATION_MOCK_HARNESS=1 ./scripts/e2e-stack.sh up
make e2e
./scripts/e2e-stack.sh down
```

The stack defaults `WAYSTATION_MOCK_STEER=1` and
`WAYSTATION_MOCK_SLOW_MS=15000` so steering and slow-turn tests are
deterministic; override either variable when a different behavior is needed.

`reset` stops whatever this stack started, drops the `waystation_v1` database
and wipes the runtime directory. `up` builds the Server and Connector when
needed, prepares isolated agent homes and DSH profiles, starts the mock LLM,
Server, DSH Web and Connector, then prints a status summary. It uses the web
client already built in `src/apps/client/dist`, so build the client first (or set
`E2E_WEB_DIR` to another build). `down` stops only the processes it started.

Useful commands:

```bash
./scripts/e2e-stack.sh status     # ports, pids, readiness, harness/session counts
./scripts/e2e-stack.sh env        # shell exports for a manual Playwright run
./scripts/e2e-stack.sh web-url    # isolated DSH Web URL (contains a launch token)
./scripts/e2e-stack.sh down
```

Runtime state and logs default to `/tmp/waystation-e2e` (override with
`E2E_RUNTIME_DIR`). Server, Connector, mock-LLM and DSH logs are under
`logs/`; the suite's login account is `state/account.json`.

Optional switches:

- `E2E_SEED_NATIVE=1` copies sample history from the operator's real agent homes
  into the isolated stack. Leave it off for a clean checkout; the copied paths
  are environment-specific.
- `E2E_STACK_SECOND_DSH=1` starts a second isolated DSH Web on `3083` for
  multi-device probes.

## What the suite covers

Playwright runs with one worker, headless, retries disabled and tests forbidden
to skip. Global setup logs in through the real REST flow, writes the browser
storage state and seeds fixed sessions; global teardown runs a read-only audit
of conversation-event invariants.

Specs cover:

- conversation flow, DSH streaming and write approval, session creation and
  model/settings selection;
- reconnect/resync, backfill, long-history first paint, giant-turn loading and
  "load earlier";
- the durable queue (`queue-send`, `steer`, failed-item retry on mobile) and
  runtime/selection state events;
- attachments and image messages, the session Files panel, and downloads;
- host pairing, the host monitor details view and its Files tab;
- mobile composer behavior, account status, multi-device flows and regressions
  such as stop races.

Test-only knobs are read from the environment, for example `E2E_BASE_URL`,
`E2E_STATE_FILE`, `E2E_SERVER_LOG` and `E2E_RUNTIME_DIR`. Running
`./scripts/e2e-stack.sh env` prints the matching exports.

## Maintainer checks

These and the Playwright suite run against the same integration stack. They are
maintainer-run checks for a release or a risky change, not part of public CI:

| Command | What it does |
| --- | --- |
| `make chaos` | Stop/reconnect/backfill races, ending with the event-log audit |
| `make audit` | Read-only audit of conversation-event invariants |
| `make e2e-perf` | Seeds ~10,000 events and measures cold first paint |
| `make e2e-soak` | Repeated disconnect/reconnect cycles |
| `make drill-rollback` | Backs up the test database, restores it into a scratch database and verifies readiness |

`make check-boot` builds the production client and runs the Playwright boot
audit at a desktop viewport; it needs Chromium but not the integration stack.
The full stack suite needs real DSH, Codex and Claude installations, which is
why it stays on the dedicated self-hosted runner and the manual workflow.

## Troubleshooting

- `up` fails with a busy port: stop the process using `18082`, `18090` or
  `3082`, then run `reset` and `up` again.
- No mock session appears: make sure `up` was called with
  `WAYSTATION_MOCK_HARNESS=1` and `./scripts/e2e-stack.sh status` reports the
  Connector online and a non-zero harness/session count.
- A test cannot log in: delete `e2e/.auth/storage-state.json`, reset the stack
  and rerun; global setup recreates it.
- The Server is not ready: check `logs/server.log` and that PostgreSQL/Redis
  containers are running with `docker ps`.

## Related documentation

- [Development](../docs/development.md) — build and unit-test commands.
- [Architecture](../docs/architecture.md) — how the three processes fit
  together.
- [API and realtime protocol](../docs/api.md) — what the suite drives.
- [Durable send queue](../docs/queue.md) — queue behavior exercised by the tests.
