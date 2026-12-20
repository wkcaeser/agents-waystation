# Operations

This guide covers running Agents Waystation for real: deployment, backups,
upgrades, disk hygiene, a reverse proxy and common failure modes. For the list of
settings see [Configuration](configuration.md).

## Single instance

Run **exactly one server process per PostgreSQL database**.

The realtime hub (live WebSocket connections), single-use realtime tickets, app
hand-off codes and Web Push delivery all live in process memory. There is no
cluster mode, leader election or shared realtime bus, and Redis is an optional
cache — it does not make two servers redundant. Two replicas against one
database would split connected clients, break live fan-out and invalidate
hand-off codes that land on the other process.

Operational implications:

- Do not run the server with more than one replica, and do not start a second
  process for a rolling restart.
- Restarting the server closes realtime sockets; clients reconnect and resume
  from their last applied sequence number.
- Attachments live on a local directory (`WAYSTATION_ASSET_DIR`, a volume in
  Docker); keep it with the database when you move an instance.
- Vertical scaling and a bigger PostgreSQL are the supported path.

## Deployment options

| Option | Use it for |
| --- | --- |
| `deploy/quickstart.sh` + `deploy/compose.yml` | Evaluation and small single-host instances; PostgreSQL, Redis and the server in one Compose project |
| `deploy/compose.production.yml` | Long-lived single-host production; its own PostgreSQL/Redis, optional in-stack Connector, host binding configurable |
| Native binaries + systemd | Existing service-management setups; see [Native systemd](#native-systemd) |

All options serve the API and the web client from the same origin. Put TLS in
front of anything that is not loopback.

## Docker quick start stack

```bash
./deploy/quickstart.sh

# or, with a prepared .env:
docker compose -f deploy/compose.yml --env-file .env up -d --build
```

- Compose project name `waystation`; services `postgres`, `redis`, `waystation`.
- The server listens on `0.0.0.0:8080` in the container, published as
  `${WAYSTATION_PORT:-8080}` on the host.
- Named volumes: `waystation_postgres-data`, `waystation_redis-data`,
  `waystation_waystation-assets`.
- `.env` is required: Compose reads it both with `--env-file` and as the
  service's `env_file`.
- `WAYSTATION_SECRET` must be set in `.env`; Compose refuses to start without it.

```bash
make docker-logs                      # follow server logs
make docker-down                      # stop and remove the containers
docker compose -f deploy/compose.yml --env-file .env ps
```

## Production Docker Compose

`deploy/compose.production.yml` runs PostgreSQL, Redis and the server, plus an
optional `connector` service behind the `connector` profile. Start from the
provided env template:

```bash
sudo mkdir -p /etc/waystation
sudo cp deploy/production.env.example /etc/waystation/docker.env
sudo chmod 600 /etc/waystation/docker.env
sudoedit /etc/waystation/docker.env       # public URL, DB password, paths

# Application settings for the server (then set WAYSTATION_SECRET and any
# SMTP/Google/registration values):
sudo install -m 600 -o root -g root .env /etc/waystation/waystation.env
sudoedit /etc/waystation/waystation.env

# Only for the in-stack Connector profile:
sudo install -m 600 -o root -g root connector.env /etc/waystation/connector.env
```

`connector.env` is just the Connector's environment (harness credentials, log
level, `WAYSTATION_CONNECTOR_SELF_UNINSTALL=0` if you do not want remote removal);
it can be an empty file.

Compose reads two **application env files** whose defaults are relative to the
`deploy/` directory:

| Compose variable | Default | Used by |
| --- | --- | --- |
| `WAYSTATION_ENV_FILE` | `../.env` | `waystation` service (`env_file`) |
| `WAYSTATION_CONNECTOR_ENV_FILE` | `../connector.env` | `connector` service (`env_file`) |

`docker compose` fails with "env file … not found" when a required file does not
exist. Either create both files at the default paths or point the variables at
your own files in `/etc/waystation/`. The connector file is only needed when the
`connector` profile is active.

Values that must be present for the server:

- `WAYSTATION_PUBLIC_URL` in the Compose env file (`${…:?}` requires it);
- `POSTGRES_PASSWORD` in the Compose env file;
- `WAYSTATION_SECRET` (≥32 characters) in the server env file. The Compose file
  supplies `WAYSTATION_DB_URL` from the in-stack PostgreSQL service, plus
  `WAYSTATION_REDIS_URL`, `WAYSTATION_WEB_DIR` and `WAYSTATION_ASSET_DIR`, so the
  env file does not need those and cannot override them.

Build and start:

```bash
# Server only:
sudo docker compose -f deploy/compose.production.yml \
  --env-file /etc/waystation/docker.env up -d --build

# With the in-stack Connector:
sudo docker compose -f deploy/compose.production.yml --profile connector \
  --env-file /etc/waystation/docker.env up -d --build
```

Details:

- The server binds `${WAYSTATION_BIND_ADDR:-127.0.0.1}:${WAYSTATION_HOST_PORT:-18081}`
  on the host. Keep the default loopback binding and terminate TLS in a proxy.
- Named volumes: `waystation-prod-postgres`, `waystation-prod-redis`,
  `waystation-prod-assets`.
- The `waystation` and (optional) `connector` services use the `json-file` log
  driver capped at 3 × 10 MB; PostgreSQL and Redis use Docker's default logging.
- **In-stack Connector:** it uses host networking and the host's PID namespace,
  mounts the agent homes and CLIs at their real absolute paths, and runs with the
  configured UID/GID. It also mounts the Docker socket **writable**, because
  removing a Host asks the Connector to remove its own container; set
  `WAYSTATION_CONNECTOR_SELF_UNINSTALL=0` to refuse that. The compose file passes
  `--acp-config ${WAYSTATION_ACP_CONFIG:-/etc/waystation/acp.json}`; create that
  JSON file (see [Configuration](configuration.md#connector)) or point the
  variable at one, otherwise the mounted path is not a usable config.
- If the machine already runs a Connector natively, omit `--profile connector`.

### Migrating from a native deployment

1. Back up the old database (`pg_dump -Fc`) and attachment directory.
2. Start the production PostgreSQL/Redis, restore the dump and copy attachments
   into the `waystation-prod-assets` volume.
3. Stop the native server and start the Docker server against the restored data.
4. Verify `/readyz` and `/api/v1/meta`, then switch the reverse proxy upstream.
5. Keep the old dump and env files until the new stack has served real traffic.

## Backup and restore

Back up three things together:

1. the PostgreSQL database;
2. the attachment directory/volume;
3. the server env file — above all `WAYSTATION_SECRET`, which signs access
   tokens and attachment URLs. Without it, restored links and sessions break.

Redis holds only rebuildable state and does not need a backup.

### Production stack

```bash
# Database
sudo docker compose -f deploy/compose.production.yml \
  --env-file /etc/waystation/docker.env exec -T postgres \
  sh -c 'pg_dump -U "$POSTGRES_USER" -d "$POSTGRES_DB" -Fc' > "waystation-$(date +%F).dump"

# Attachments
sudo docker run --rm -v waystation-prod-assets:/data -v "$PWD":/backup alpine \
  tar czf "/backup/waystation-assets-$(date +%F).tgz" -C /data .

# Secrets and application config (docker.env points at the two env files)
sudo install -m 600 /etc/waystation/docker.env "/etc/waystation/docker.env.$(date +%F)"
sudo install -m 600 /etc/waystation/waystation.env "/etc/waystation/waystation.env.$(date +%F)"
```

### Quick start stack

```bash
docker compose -f deploy/compose.yml --env-file .env exec -T postgres \
  sh -c 'pg_dump -U "$POSTGRES_USER" -d "$POSTGRES_DB" -Fc' > "waystation-$(date +%F).dump"

docker run --rm -v waystation_waystation-assets:/data -v "$PWD":/backup alpine \
  tar czf "/backup/waystation-assets-$(date +%F).tgz" -C /data .
```

The dump and the attachment archive contain password/token hashes, prompt text,
uploaded files and the append-only `audit_events` table (audit metadata, client
IPs and user agents). Store them encrypted and access-controlled, and keep
several generations — an upgrade that fails needs the pre-upgrade dump.

### Restore

Restore into empty PostgreSQL and attachment volumes (a new stack, or volumes you
have emptied), then start the server so embedded migrations run and the schema
version is recorded:

```bash
sudo docker compose -f deploy/compose.production.yml \
  --env-file /etc/waystation/docker.env up -d postgres

sudo docker compose -f deploy/compose.production.yml \
  --env-file /etc/waystation/docker.env exec -T postgres \
  sh -c 'pg_restore -U "$POSTGRES_USER" -d "$POSTGRES_DB" --no-owner' \
  < waystation-YYYY-MM-DD.dump

# Restore attachments into the volume
sudo docker run --rm -v waystation-prod-assets:/data -v "$PWD":/backup alpine \
  sh -c 'rm -rf /data/* && tar xzf /backup/waystation-assets-YYYY-MM-DD.tgz -C /data'

sudo docker compose -f deploy/compose.production.yml \
  --env-file /etc/waystation/docker.env up -d
```

Then check `curl -fsS https://your-server.example/readyz` and
`/api/v1/meta`. Restore drills are worth scheduling: a backup is only proven when
it has been restored once.

## Upgrades

1. Back up PostgreSQL, attachments and the env files (see above).
2. Build or pull the new images.
3. Recreate the services:

   ```bash
   sudo docker compose -f deploy/compose.production.yml --profile connector \
     --env-file /etc/waystation/docker.env up -d --build
   ```

4. Watch the server log; migrations are embedded in the binary and run
   automatically at startup. Startup takes a PostgreSQL advisory lock, verifies
   the SHA-256 checksum of every already-applied migration, and refuses to start
   if an applied migration's embedded file changed; never edit a shipped
   migration, add a new one instead. Legacy rows without checksums are
   backfilled from the embedded files.
5. Reload clients (a hard refresh) after the server is healthy. Server and web
   client are released as a compatible pair; do not mix a new server with a
   cached old bundle for long. The server serves the web client (current
   preview: vendored DeepSeek Harness Web 0.3.0-rc.3), so a server/web-only
   upgrade needs no client reinstall: refresh or restart the browser, Android
   app or desktop app. The Windows/macOS desktop package bundles a Connector
   sidecar; install a new desktop package when that sidecar or the native shell
   changes. Android loads the server's web client into its content WebView and
   has no Connector sidecar, so it needs a new APK only when the native shell
   changes.

> **Destructive migrations — back up before upgrading from an older database.**
> Migration `018_drop_v1_timeline.sql` drops the retired timeline tables, and
> migration `021_windowed_session_log.sql` **deletes all stored session events**
> and resets session cursors. They are intentional and irreversible. Rolling the
> server binary back does not restore the dropped rows; restoring the backup is
> the only rollback. After 021 the host's native agent sessions are the system of
> record: sessions are re-materialized from the Connector on open, but history
> whose native files are gone cannot be recovered.

> **Canonical Harness migration:** migration `024_session_aliases.sql` is
> additive. On the first canonical Native Store snapshot the Server migrates
> legacy ACP Claude rows onto their canonical Claude session, archives the old
> rows, records old session ids in `session_aliases`, and disables the obsolete
> ACP Claude Harness. Legacy transcript windows are re-materialized from the
> native session files under canonical event ids; queue, attachments and file
> metadata are carried forward. Back up the database first as usual; old
> bookmarks and queue/API references continue to resolve through the alias.

> **Additive recovery/runtime migrations:** `026_session_window_repair.sql`
> adds the `session_event_coverage.needs_repair` recovery flag,
> `027_session_event_identity_indexes.sql` adds `session_events` identity
> indexes, `029_session_event_source_ordinal_index.sql` adds the
> `(session_id, type, source_ordinal)` index, and
> `028_session_runtime_source.sql` adds `session_runtime.source` (default
> `connector`; legacy `connector_disconnected` interrupted rows are marked
> `server`). They do not delete session events; `doctor`/`status` can inspect a
> local Connector index from before the outbox quarantine column without
> migrating it.

There are no down migrations. Keep the previous image tagged (for example
`docker tag waystation:production waystation:rollback-YYYYMMDD`) before an
upgrade; the prune script never removes tagged images.

## Session window repair

The Server treats the retained event window as a cache of the Host's native
session and repairs a damaged live window automatically:

- when a Host's Connector reconnects, the Server scans that Host's sessions and
  re-materializes each damaged window without waiting for a browser
  subscription;
- before a client subscribes to a session, the Server runs the same check again.

A window is damaged when events exist without turn metadata, events reference
turns that are no longer in the retained turn index, events appear after a
closed turn's `turn/end` (for example a DSH continuation turn folded into the
previous turn), or the open turn has lost its retained predecessor. The Server
clears the live window and asks the Host to materialize the newest complete
turns plus the open turn from the native session. The Connector-reconnect pass
logs `re-materializing damaged session window`; no database intervention is
needed.
Because the native session is the source of truth, a session whose native files
were deleted cannot be rebuilt.

## Disk hygiene

Every image rebuild adds BuildKit cache and can leave untagged images behind; a
day of redeploys can grow `/var/lib/docker` by gigabytes on a small host.

```bash
./deploy/prune-storage.sh               # same as make docker-prune
KEEP_BUILD_CACHE=5GB ./deploy/prune-storage.sh
PRUNE_AFTER_BUILD=0 ./deploy/quickstart.sh   # skip the automatic prune
```

The script trims the BuildKit cache (keeping 3 GB so incremental rebuilds stay
fast) and removes dangling images only. Tagged images (including `:rollback-*`),
images referenced by a container, containers and volumes are left alone.

For deeper reclamation, deliberately:

- `docker image prune -a` removes every unreferenced tag, including rollback
  images;
- `go clean -cache` drops the Go build cache;
- `journalctl --vacuum-size=100M` bounds the systemd journal.

## Reverse proxy

Terminate TLS in front of the server. The proxy must forward the WebSocket
upgrade, preserve `Host`, and allow uploads up to the attachment cap (100 MiB by
default). Example nginx configuration:

```nginx
# http context
map $http_upgrade $connection_upgrade {
    default upgrade;
    ''      close;
}

server {
    listen 443 ssl;
    http2 on;
    server_name your-server.example;

    # Attachment uploads are capped at 100 MiB by default.
    client_max_body_size 110m;

    location / {
        proxy_pass http://127.0.0.1:18081;   # quick start: 127.0.0.1:8080
        proxy_http_version 1.1;
        proxy_set_header Host $host;
        proxy_set_header X-Real-IP $remote_addr;
        proxy_set_header X-Forwarded-For $remote_addr;
        proxy_set_header X-Forwarded-Proto $scheme;
        proxy_set_header Upgrade $http_upgrade;
        proxy_set_header Connection $connection_upgrade;
        proxy_buffering off;
        proxy_read_timeout 3600s;
        proxy_send_timeout 3600s;
    }
}
```

- Set `WAYSTATION_PUBLIC_URL=https://your-server.example` so cookies are `Secure`
  and email/asset links use the public origin.
- Set `WAYSTATION_TRUST_PROXY=true` **only** behind a reverse proxy you control.
  Prefer overwriting `X-Forwarded-For` with `$remote_addr` as in the example
  above; if the proxy appends instead, the Server reads the rightmost validated
  hop so a client-supplied prefix cannot spoof its address. Leave the flag
  `false` when no trusted proxy is in front.
- `proxy_buffering off` and the long read timeout keep streaming replies and the
  realtime socket alive through idle periods.
- Do not strip `Authorization` or the session cookies.
- This example proxies only the Waystation Server; DSH Web is a separate
  loopback service used by the Connector and is not part of this vhost.

## Native systemd

Server unit example:

```ini
[Unit]
Description=Agents Waystation server
After=network-online.target postgresql.service
Wants=network-online.target

[Service]
User=waystation
EnvironmentFile=/etc/waystation/waystation.env
ExecStart=/usr/local/bin/waystation-server
Restart=on-failure
RestartSec=3
NoNewPrivileges=true
ProtectSystem=full
ReadWritePaths=/var/lib/waystation/assets

[Install]
WantedBy=multi-user.target
```

Run it as a dedicated user that can read the web client directory and write
`WAYSTATION_ASSET_DIR` (set that variable in the env file to the
`ReadWritePaths` directory). Migrations run on every start and are idempotent.

Connector: `waystation-connector service install --now` writes a systemd user
unit; add `--system` as root for a system unit. The unit embeds the resolved
server URL and state directory. Run the Connector as the OS user that owns the
agent homes and the workspace, and keep its state directory private (it holds
the bearer token in a `0600` `state.json`).

## Health, logs and metrics

| Endpoint | Meaning |
| --- | --- |
| `GET /healthz` | Process is alive; does not touch the database |
| `GET /readyz` | Pings PostgreSQL (503 `db_unavailable` on failure); Redis status is reported but does not fail readiness |
| `GET /metrics` | Prometheus text; requires `Authorization: Bearer $WAYSTATION_METRICS_TOKEN` when a token is configured, and is 404 outside development without one |

```bash
curl -fsS https://your-server.example/readyz
curl -fsS -H "Authorization: Bearer $METRICS_TOKEN" https://your-server.example/metrics
docker compose -f deploy/compose.yml --env-file .env logs -f waystation
journalctl -u waystation -f
```

Server logs are structured text on stdout: startup, migration progress,
Connector connect/disconnect, authentication failures, session window repair and
queue/GC warnings, with a request id where a request triggered the message.
There is no per-request access log. A best-effort audit log is stored in
`audit_events`, pruned by `WAYSTATION_AUDIT_RETENTION` and exposed per user
through `GET /api/v1/audit` (see [Security](security.md#audit-log)); it has no
export or administrator-wide view, and failed-login rows are not listable
through the API.
Prompt text and attachment contents are not logged.

## Troubleshooting

| Symptom | Likely cause | Fix |
| --- | --- | --- |
| Startup exits with `configuration error` | Missing/invalid env value | Fix the named variable; `WAYSTATION_SECRET` must be ≥32 chars, not the example; any `WAYSTATION_S3_*` value refuses startup |
| Startup reports a migration checksum mismatch | An already-applied embedded migration file was edited (or the database came from a different migration history) | Do not edit applied migrations; restore the matching database backup or use the matching server version. Startup intentionally refuses to run with an altered history |
| `/readyz` returns 503 | PostgreSQL unreachable or wrong DSN | Check `WAYSTATION_DB_URL`, container health and network |
| Login redirects in a loop / cookies not set | `WAYSTATION_PUBLIC_URL` does not match the browser origin, or the proxy rewrites `Host` | Align public URL and proxy headers; restart the server |
| Realtime disconnects, sessions do not update | Proxy not forwarding WebSocket upgrade, short timeouts, or buffering | Use the proxy settings above; check `Upgrade`/`Connection` and read timeout |
| Attachment upload fails 413 | Proxy body limit below the 100 MiB attachment cap | Raise `client_max_body_size` (or lower the cap) |
| Attachment link 404s | `WAYSTATION_PUBLIC_URL` mismatch, or the asset volume is missing | Fix the origin; restore/mount the asset volume |
| Invite required / registration closed | `WAYSTATION_REGISTRATION_MODE=invite` or `WAYSTATION_MAX_USERS` reached | Mint a code on the server CLI, or adjust the cap |
| Email never arrives | Wrong SMTP URL/credentials, or sender rejected | Check the server log; test the mailbox; see [Configuration](configuration.md#email) |
| Connector always offline | Server URL wrong for that network, token revoked, or two Connectors on one state dir | `waystation-connector status --online` (reports `status.json` connection, watcher and outbox health), then `doctor`; re-pair with `--force` if needed |
| A DSH session never appears | Its file uses a newer format than this Connector build, or the DSH watch/scan failed | `waystation-connector doctor` reports `dsh_unsupported_version` for known unsupported formats and watcher state; upgrade the Connector or fix the DSH home |
| Host shows a harness as read-only | Missing agent CLI or credential | Install the CLI or set the documented env variable, then restart the Connector |
| File preview or download fails with 404/502 | The Host is offline, the path is outside the Connector's workspace roots / session working directory, or the Connector lacks `host.file.v1` | Check the Host is online, pass an absolute path, and confirm the path is under a `--workspace-root`; update the Connector if it predates host files |
| Session shows partial recent turns after a reconnect | A damaged live window | No action: the Server re-materializes damaged windows on Connector reconnect and before subscriptions; check the log line `re-materializing damaged session window`. If the native session files are gone, the window cannot be rebuilt |
| External links do nothing in the desktop or Android app | The installed shell lacks the remote opener capability or opener plugin | Install a current desktop or Android package containing the remote capability (`opener:allow-open-url`, scope `http://`/`https://`) and the Tauri opener plugin; the web client comes from the Server, but that capability and plugin belong to the native shell |
| Push subscriptions stop working after a restart | VAPID keys were generated ephemerally | Pin `WAYSTATION_VAPID_PUBLIC_KEY`/`PRIVATE_KEY` |
| Session history disappears after an upgrade | The pre-windowed database migration 021 clears stored events by design | Reopen the session so it is re-materialized from the host; restore the backup if native files are gone |
