# Getting started

This guide takes a clean machine to a first agent session visible in the web
client. You can start on the hosted instance in under a minute, or self-host
with Docker Compose (recommended for private code); a source checkout is
described at the end.

Agents Waystation is at **0.1.3 preview** (API v1, WTP v2). Desktop installers
are unsigned, the CI Android APK is a preview build signed with the project
preview (debug) key (the v0.1.3 APK is intended to use the project's retained
preview key, signing certificate to be verified before release, which differs
from the published v0.1.2 GitHub APK key, so installing it over v0.1.2 requires
uninstalling v0.1.2 first), and the web client is Chinese-first (English
strings are included). See the [0.1.3 downloads](releases/v0.1.3.md#downloads)
for the Windows x64 installer, Android arm64 APK, and Server/Connector binaries.

## Before you start

| Requirement | Notes |
| --- | --- |
| Docker Engine with Compose v2 (Option B) | `docker compose version` must work |
| A free port (Option B) | `8080` by default; override with `WAYSTATION_PORT` |
| A machine to control | It needs the agent CLI you want to use (Codex, Claude Code, DSH or an ACP agent) |
| Linux or macOS for the Connector | The shell installer targets Linux/macOS; Windows uses the PowerShell installer. The server runs anywhere Docker runs |

## Option A: use the hosted instance

Open [https://aw.wkcaeser.top](https://aw.wkcaeser.top) and register an account.
Registration is open and requires email verification; Google sign-in is enabled
when the instance is configured for it. Then continue with
[Create the first account](#2-create-the-first-account) — the rest of the flow
is identical.

The hosted instance is a best-effort preview run by the maintainer: no
availability guarantee, no data-retention guarantee, and a shared server. Use it
to evaluate the product; self-host for private repositories, credentials or
long-lived use. Desktop and Android packages default to this server.

## Option B: self-host with Docker Compose

### Start the server

```bash
git clone https://github.com/wkcaeser/agents-waystation.git
cd agents-waystation
./deploy/quickstart.sh
```

`./deploy/quickstart.sh`:

1. creates `.env` with mode `600` and writes a random `WAYSTATION_SECRET` when
   one is missing (or is still the example value);
2. writes `WAYSTATION_ENV=production`, a matching `WAYSTATION_PUBLIC_URL` and
   `WAYSTATION_REQUIRE_EMAIL_VERIFICATION=false` when those keys are absent;
3. builds the server image and starts PostgreSQL, Redis and the server with
   `deploy/compose.yml`;
4. polls `http://127.0.0.1:8080/readyz` until the server answers (about two
   minutes worst case);
5. trims Docker build cache afterwards (skip with `PRUNE_AFTER_BUILD=0`).

To use another host port, run `WAYSTATION_PORT=9000 ./deploy/quickstart.sh`;
the script writes the matching public URL.

Open the instance:

```text
http://127.0.0.1:8080/
```

Useful commands:

```bash
make docker-logs     # follow server logs
make docker-down     # stop the stack
./deploy/prune-storage.sh   # reclaim build cache / dangling images
```

The quick start explicitly disables email verification. If you later configure
SMTP on a publicly reachable instance, set
`WAYSTATION_REQUIRE_EMAIL_VERIFICATION=true` and follow
[Configuration](configuration.md#email) and [Operations](operations.md).

## 2. Create the first account

Open `http://127.0.0.1:8080/` and register an email/password account (or sign in
with Google if the operator configured it).

- With no SMTP configured, the server auto-verifies new accounts so the first
  user can pair a machine immediately.
- With SMTP and verification enabled, the server emails a link that is valid for
  24 hours; the resend endpoint has a 60-second cooldown. An unverified account
  is rejected when it tries to create a Host (`email_verification_required`).
- Registration can be limited by `WAYSTATION_REGISTRATION_MODE=invite` and
  `WAYSTATION_MAX_USERS`; operators mint invite codes on the server CLI. See
  [Configuration](configuration.md#registration-policy).

## 3. Connect the machine that has your agents

In the web client, open the **Hosts** panel and click **+ Connect**. The dialog
mints a one-time pairing code:

- 8 characters from `ABCDEFGHJKLMNPQRSTUVWXYZ23456789` (no `0/O`, `1/I/L`);
- valid for 10 minutes and single use;
- only issued to a verified account;
- exchanged by the Connector at the server URL you give it.

![Hosts panel with a connected host](images/web-overview.png)

Run the installer on the machine that should host the agents. Linux/macOS:

```bash
git clone https://github.com/wkcaeser/agents-waystation.git
cd agents-waystation
./deploy/install-connector.sh \
  --server http://127.0.0.1:8080 \
  --pair-code ABCDEFGH
```

Windows (PowerShell):

```powershell
git clone https://github.com/wkcaeser/agents-waystation.git
cd agents-waystation
.\deploy\install-connector.ps1 -Server http://127.0.0.1:8080 -PairCode ABCDEFGH
```

Use the address the machine can reach: `http://127.0.0.1:8080` only works for a
Connector on the same host; otherwise use the LAN address or an HTTPS domain.
`http://` upgrades to `ws://`, `https://` to `wss://`.

The installer:

- uses `--binary`/`-Binary`, an existing `bin/waystation-connector[.exe]`, a
  local Go build, or downloads the matching release asset (`--download` forces
  the download on Linux/macOS; `--version 0.1.3` / `-Version 0.1.3` pins the
  asset when downloading);
- installs `waystation-connector` into `~/.local/bin` (or `/usr/local/bin` when
  run as root), and on Windows into `%LOCALAPPDATA%\AgentsWaystation`;
- pairs the machine and persists the server URL and token in the Connector state
  directory;
- starts the Connector through the platform service mechanism.

| Platform | State directory | Service |
| --- | --- | --- |
| Linux | `~/.waystation/connector` | systemd user unit (`--system` installs a root system unit and uses `/var/lib/waystation-connector`) |
| macOS | `~/.waystation/connector` | user LaunchAgent |
| Windows | `%USERPROFILE%\.waystation\connector` | hidden per-user startup entry; there is **no native Windows service** |

Skip service installation for containers or custom supervision with
`--no-service`/`-NoService`; skip pairing with `--no-pair`/`-NoPair` and pair
later. To pair without an installer:

```bash
waystation-connector pair --server https://your-server.example --pair-code ABCDEFGH
waystation-connector run --state-dir ~/.waystation/connector
```

Verify the pairing from either side:

```bash
waystation-connector status --online
waystation-connector doctor
```

`status --online` performs a read-only health check against the server;
`doctor` checks the state directory, credentials, server reachability, the local
harnesses, DSH Web/Bridge and ACP configuration, file watchers, outbox age and
unsupported DSH session formats.

## 4. Check what the Connector found

The Connector scans the standard agent homes; `--workspace-root` (repeatable,
default: the user's home) bounds which working directories and files it may
touch.

| Harness | Native Store (sessions discovered from) | Required to start a turn |
| --- | --- | --- |
| Codex | `$CODEX_HOME` / `~/.codex` (JSONL rollouts and SQLite thread stores) | `codex` on `PATH`; read-only browsing works without it |
| Claude Code | `$CLAUDE_CONFIG_DIR` / `~/.claude` | a logged-in Claude Code CLI, or `ANTHROPIC_BASE_URL` plus `ANTHROPIC_AUTH_TOKEN`/`ANTHROPIC_API_KEY` |
| DeepSeek Harness (DSH) | `$DSH_HOME` / `~/.dsh` (headless CLI or DSH Web) | `dsh` on `PATH` and `DEEPSEEK_API_KEY`, `OPENCODE_API_KEY` or `OPENCODE_GO_API_KEY`; without a key, sessions stay read-only |
| Standalone ACP agents | the JSON file passed with `--acp-config` (only when no native Harness covers that agent family) | the agent command listed in that JSON |

`harness list` prints the detected harnesses and their capabilities. A host can
be connected but show a harness as read-only; that is the normal result when a
credential or CLI is missing. See [Configuration](configuration.md#connector)
for every flag and the ACP JSON shape.

For Codex, the Connector reads the model catalog from the `codex` CLI on the
selected Host. The picker reflects the Host's configured default model and
provider and shows the reasoning effort choices reported for each model. If the
CLI cannot report its catalog, existing sessions are still discoverable, but
model selection may be unavailable.

For DSH, the Connector uses the native session store and, when available, a
loopback DSH Web instance for model selection and live streaming. It reads DSH
Web's `models/catalog` Remote namespace (with a fallback to the older
`session/modelCatalog` endpoint), and the Server-served web client embeds the
vendored DeepSeek Harness Web 0.3.0-rc.3 UI.

One Native Store maps to one Harness. If `--acp-config` declares an ACP wrapper
whose name maps to a native family (`claude`, `codex`, or `dsh`), its driver
capabilities are merged into that family's Harness and its separate ACP row is
hidden; for example Claude Code ACP becomes an internal Claude Code driver.
ACP-only agents with no native file store still appear as ACP Harnesses.

## 5. Open a session

Sessions appear in the sidebar under their workspace. The web client groups
sessions by canonical working directory across harnesses, so the same
directory reported by Codex (`\\?\C:\...` on Windows) and DSH or Claude
(`C:\...`) is one workspace; every workspace title names its host (and lists all
hosts when a path is shared), keeping same-named directories from different
machines distinct. Everything is the same responsive client in a browser, the
desktop app and the Android app: send a prompt, answer approvals, stop a run,
queue or steer a follow-up, and switch model or permission where the harness
exposes them. In the model picker, browse by provider or search by model
name, ID, or provider. On phones the picker opens as a bottom sheet. Older
history loads on demand.

![Conversation with tool calls and completed turns](images/web-session.png)

Older history is not stored on the server indefinitely: PostgreSQL keeps the
newest complete turns plus the open turn, and the Connector relays older pages
from the native agent session when you scroll back. A session idle for 72 hours
is dropped from the server and re-materialized the next time you open it, so
plan for the agent's own session files to be the system of record.

Damaged live windows are repaired automatically. When the Connector reconnects,
and before a client subscribes, the Server looks for events after a closed
turn's `turn/end`, orphaned events or missing turn metadata, clears the window
and re-materializes the newest complete turns plus the open turn from the Host's
native session. No manual database action is needed, and a session whose native
files are gone cannot be rebuilt.

File links and Markdown file mentions in a DSH 0.3 conversation open
Waystation's preview panel (text and images, **Download**, line targeting)
instead of a stock document-preview tab; see [Host files](files.md).

![A DeepSeek Harness session with the model and effort picker in the composer](images/web-session-dsh.png)

Host detail tabs show CPU, memory, disks, processes, accelerators and Docker
containers; see [Host monitoring](monitoring.md).

![Host detail dialog on the Processes tab](images/web-host-processes.png)

## 6. Desktop and Android apps

Both shells ask for the server URL on a local **Connect** screen and then load
that server's web client. The URL is stored locally; changing servers does not
copy accounts or history. The workspace UI is always the Server's web client
(Android loads it into a content WebView after sign-in), and external `http(s)`
links are opened in the system default browser through the Tauri opener plugin's
`open_url` command rather than inside the app WebView; the remote capability is
the `opener:allow-open-url` grant scoped to `http://` and `https://` URLs plus
only the notification permission check/request/notify commands used by Tauri's
injected Notification shim.
The local Connect screen still uses the `open_external` app command for browser
hand-offs such as Google sign-in. In a plain browser, external links open in a
new tab.

![Desktop Connect screen](images/connect-desktop.png)

- **Desktop** (Windows, macOS): a Tauri app that bundles a Connector sidecar, so
  the machine it runs on can host sessions without a separate installer. It
  reuses the signed-in server session to pair the local Connector.
- **Android**: a viewer/controller shell. It does **not** run a Connector or scan
  files on the phone. Serve the server over HTTPS for a LAN address (the app
  rejects cleartext except `http://localhost`/`http://127.0.0.1`, and
  `127.0.0.1` on a phone means the phone itself; the platform also allows only
  its own bundled `tauri.localhost` asset origin). File cards and `/api/file`
  links open the system **save as** picker.

Both shells load the server's web client, so server and web-client updates appear
after a refresh or app restart without reinstalling. The desktop package also
bundles a Connector sidecar; reinstall it when that sidecar changes. The Android
shell has no sidecar.

The preview release publishes a Windows desktop installer; a macOS bundle is
built by the manual `desktop-mobile` workflow.

![Android Connect screen](images/connect-mobile.png)

![Session on a phone](images/web-mobile-session.png)

Desktop installers are unsigned (expect operating-system warnings) and the APK
from CI is signed with the shared preview (debug) keystore, so it is installable
but not for distribution. There is no iOS build. Details:
[Desktop app](desktop.md) and [Android app](android.md).

## Run from source

Requirements: Go `1.27.3`, Node `22+` with pnpm `10.15.0`, and Docker for the
development databases.

```bash
cp .env.example .env          # then set WAYSTATION_SECRET (>= 32 chars)
make db-up                    # PostgreSQL on 127.0.0.1:55432, Redis on :56379
make build-client             # static client bundle in src/apps/client/dist
make dev-server               # Go server using .env values
make dev-connector            # Connector against http://127.0.0.1:8080
```

Open `http://127.0.0.1:8080/`. The development databases use user `waystation`,
password `waystation_dev_password`, database `waystation`.

There is no separate client dev server: the client is a static esbuild bundle
and the Go server serves it. After changing client code, rerun
`make build-client` and refresh the page.

Other useful targets:

| Command | What it does |
| --- | --- |
| `make build` | Builds server, connector and client bundle |
| `make check` | Repository checks, version/protocol checks, Go tests and vet, TypeScript checks and client tests |
| `make test` | Go tests/vet plus TypeScript type checks and client tests |
| `make protocol` | Regenerates protobuf bindings after a `.proto` change |

`make check` needs `pnpm install` and, for the protocol step, `buf` and
`protoc-gen-go`. Database-backed Go tests are skipped unless
`WAYSTATION_TEST_DB_URL` points at a disposable PostgreSQL database. Database
migrations are embedded in the server and run automatically at startup.

## Next steps

- [Configuration](configuration.md) — every server variable and Connector flag.
- [Operations](operations.md) — production deployment, upgrades, backups,
  reverse proxy.
- [Security](security.md) — trust model and hardening checklist.
- [Architecture](architecture.md) — how the server, Connector and protocol fit
  together.
