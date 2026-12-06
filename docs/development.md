# Development

This guide covers building, testing, and releasing Agents Waystation from the
source tree. For the user-facing quick start see
[Getting started](getting-started.md); for deployment see
[Operations](operations.md).

## Toolchain

| Tool | Version | Used for |
| --- | --- | --- |
| Go | 1.27.3 (`go.work`, module `go.mod` files) | Server, Connector, protocol generation. Release binaries use `CGO_ENABLED=0` |
| Node.js | 22+ (`.node-version` pins 22.23.4) | Web client build and repository scripts |
| pnpm | 10.15.0 (`packageManager`) | Workspace install and build |
| Python | 3.x | `scripts/check_repo.py`, version checks, artifact manifests |
| buf | 1.50.0 | Protobuf lint and generation |
| protoc-gen-go | 1.36.6 | Generated Go protobuf bindings |
| protoc-gen-es | 2.17.0 (root dev dependency) | Generated TypeScript protobuf bindings |
| Rust | stable toolchain (crate `rust-version` 1.77) | Tauri 2 desktop and Android shells |
| Docker | Compose v2 | Local PostgreSQL/Redis and the Compose smoke test |
| JDK 17, Android SDK 35, build-tools 35, NDK 27.2.12479018 | — | Android APK builds |

`node_modules/.bin` and `$(go env GOPATH)/bin` are added to `PATH` by the
protocol targets, so `buf` and `protoc-gen-*` must be installed there (or on
`PATH`).

## Repository layout

```text
src/
├── apps/
│   ├── client/               # React client, build.mjs, vendored DSH web shell
│   └── shell-desktop/        # Tauri 2 desktop + Android project
├── packages/
│   ├── protocol/             # .proto files + generated Go/TS bindings
│   └── client-core/          # transport and event fold, no React
└── services/
    ├── server/               # Go server, REST/WTP v2, embedded migrations
    └── connector/            # Go Connector and harness adapters
deploy/                       # Dockerfile, Compose, quickstart, installer scripts
e2e/                          # Playwright integration suite
scripts/                      # build, check, version, release and e2e helpers
```

### Code map

| Path | Responsibility |
| --- | --- |
| `src/services/server/cmd/waystation-server` | Server entry point; `registration-code` subcommand |
| `src/services/server/cmd/eventadmin`, `dbadmin`, `v2probe` | Operational helpers for the event log, database tasks and protocol probes |
| `src/services/server/internal` | Config, auth, HTTP API, WebSocket transport, session/event storage, attachments, Web Push, login portal |
| `src/services/server/internal/migrations` | Embedded PostgreSQL migrations, applied at startup |
| `src/services/connector/cmd/waystation-connector` | Connector entry point |
| `src/services/connector/internal` | Codex/Claude/DSH/ACP adapters, native session discovery, ingest, durable queue, host metrics |
| `src/packages/protocol/proto` | Protobuf definitions for the v2 protocol |
| `src/packages/protocol/gen` | Generated Go and TypeScript bindings (tracked) |
| `src/packages/client-core` | Connection, resume and event-fold logic without React |
| `src/apps/client/src` | `aw.services` integration layer and Waystation surfaces |
| `src/apps/client/vendor/dsh` | Vendored DeepSeek Harness web shell and packages |
| `src/apps/shell-desktop/src-tauri` | Tauri Rust host, window/tray code, desktop Connector sidecar |
| `src/apps/client/connect.html`, `shell.html`, `settings.html` | Shell-only Connect screen, frameless title bar, local settings |
| `deploy/` | Single-node and production Compose files, installers, Dockerfiles |
| `e2e/v2` | Playwright integration tests and global setup/teardown |
| `scripts/` | `check_repo.py`, `version.py`, `build-sidecar.sh`, `android-patch-manifest.mjs`, `e2e-stack.sh`, artifact manifest helper |

## Build

### Web client

```bash
pnpm install --frozen-lockfile
pnpm --filter @waystation/client build
```

`src/apps/client/build.mjs` produces a self-contained static bundle in
`src/apps/client/dist` with esbuild. There is **no Vite step** and no Node
runtime in the product; `make dev-client` no longer exists. The build also
emits `connect.html`, `shell.html`, `settings.html`, `client-config.js` and the
service worker, and copies the shell assets into `dist`.

`client-config.js` carries build-time client settings and is generated, never
edited. A fork (or a private build) can override them through the environment:

| Variable | Default | Effect |
| --- | --- | --- |
| `WAYSTATION_DEFAULT_SERVER_URL` | `https://aw.wkcaeser.top` | Server pre-filled on the desktop/Android Connect screen (users can change it) |
| `WAYSTATION_GOOGLE_ANDROID_CLIENT_ID` | empty | Android Credential Manager client; empty falls back to the browser Google flow |
| `WAYSTATION_GOOGLE_DESKTOP_CLIENT_ID` | empty | Desktop native Google sign-in audience |
| `WAYSTATION_GOOGLE_DESKTOP_CLIENT_SECRET` | empty | Installed-app OAuth client secret for the desktop native flow |

The server serves that directory at the origin root, using `WAYSTATION_WEB_DIR`
(default `src/apps/client/dist`). Rebuild and restart deployments that use the
Docker image after client changes, and refresh the browser after a local
rebuild: there is no client dev server.

### Server and Connector

```bash
make build            # server + connector + web client
make build-server     # bin/waystation-server
make build-connector  # bin/waystation-connector
make build-client     # same as the pnpm client build above
```

The release workflows build both Go binaries with `CGO_ENABLED=0`.

Desktop and Android packaging use the same Tauri project; see
[Desktop app](desktop.md) and [Android app](android.md) for their prerequisites
and bundle recipes.

### Common make targets

| Target | Effect |
| --- | --- |
| `make check` | Repository checks, version check, buf lint plus generated-code drift, Go tests/vet, TypeScript typecheck and Vitest suites |
| `make test` | Go tests/vet plus TypeScript typecheck and unit tests |
| `make build` | Server, Connector and web client |
| `make db-up` / `make db-down` | Start/stop development PostgreSQL and Redis |
| `make dev-server` / `make dev-connector` | Run the server or Connector with values from `.env` |
| `make protocol` | Regenerate Protobuf Go and TypeScript bindings |
| `make version-check` | Compare `version.json` with every mirrored version literal |
| `make fmt` | `gofmt` and `buf format` |
| `make desktop-sidecar` / `make desktop-build` | Build the Connector sidecar / the desktop app; see [Desktop app](desktop.md) |
| `make e2e` | Playwright suite against a running isolated stack |
| `make docker-up` / `make docker-down` | Single-node Docker Compose deployment |

## Local development

```bash
cp .env.example .env    # set a random WAYSTATION_SECRET of at least 32 chars
make db-up              # PostgreSQL 127.0.0.1:55432, Redis 127.0.0.1:56379
pnpm install --frozen-lockfile
pnpm --filter @waystation/client build
make dev-server         # sources .env, then go run
make dev-connector      # in a second shell
```

`make db-up` starts PostgreSQL with database/user `waystation` and password
`waystation_dev_password`, and Redis on `56379`. `.env.example` already carries
matching DSNs.

`make dev-server` and `make dev-connector` load `.env` into the process
environment before `go run`. The Connector defaults to
`http://127.0.0.1:8080`; pair it with a one-time code from **Hosts → + Connect**
in the web client. The Connector persists the server URL after pairing, so later
runs need no `--server`.

The client is served from `dist`; after changing client source, rerun
`pnpm --filter @waystation/client build` and refresh. For a separately hosted
client or the Tauri shells, add the exact origin to
`WAYSTATION_ALLOWED_ORIGINS` in `.env`. A client served by the server at the
origin root needs no CORS configuration.

Database-backed Go tests use `WAYSTATION_TEST_DB_URL` when it is set; otherwise
the database parts skip. `make check` is the pre-commit gate, and new behavior
needs tests.

## Version policy

`version.json` is the single release source:

```json
{ "version": "0.1.1", "channel": "preview", "protocol": "2" }
```

`python3 scripts/version.py --check` (also part of `make check`) requires these
literals to match it:

- `src/apps/shell-desktop/src-tauri/tauri.conf.json` (`version`)
- `src/apps/shell-desktop/src-tauri/Cargo.toml` (`package.version`)
- `src/services/connector/internal/version.go` (`ConnectorVersion`)
- `src/apps/client/src/aw-services.client.ts` (`BRAND_VERSION`)

The Android `versionCode` is derived in CI as
`major * 1_000_000 + minor * 1_000 + patch`, which is `1001` for `0.1.1`. It
must never decrease: Android rejects an upgrade whose `versionCode` is lower
than the installed APK's.

Those files are consumed by Tauri, Cargo, the Connector binary and the client;
run `make version-check` after any bump and let it name the files that still
drift.

## Protocol generation

The protocol is defined in
`src/packages/protocol/proto/waystation/v2/*.proto`.

1. Edit the `.proto` files.
2. Run `make protocol` (buf 1.50 with `protoc-gen-go` and `protoc-gen-es`).
3. Commit the `.proto` and generated `gen/go` / `gen/ts` files together.

Generated bindings are tracked. `make protocol-check` runs `buf lint`, regenerates
the bindings, and fails if `git diff` reports stale output; `make check` includes
it. `make fmt` formats both Go and `.proto` sources.

## Testing

| Layer | Command | Notes |
| --- | --- | --- |
| Repository, version, protocol | `make check` | Runs `scripts/check_repo.py`, the artifact-manifest tests, `version-check`, `protocol-check`, and then `make test` |
| Go | `go test ./src/services/server/...` and `go test ./src/services/connector/...` | `make test` also runs `go vet` in both modules; database tests need `WAYSTATION_TEST_DB_URL` |
| TypeScript | `make test` | Typechecks the protocol bindings, client-core and client, then runs the client-core and client Vitest suites |
| Integration / E2E | `make e2e` | Playwright suite in `e2e/v2`; requires the isolated stack described below and `e2e/README.md` |
| Platform smoke | Manual | Desktop on Windows/macOS and Android on an emulator or device; not covered by the public CI |

The Playwright suite needs an isolated server, Connector, mock LLM and DSH Web:

```bash
./scripts/e2e-stack.sh reset
WAYSTATION_MOCK_HARNESS=1 ./scripts/e2e-stack.sh up
make e2e
./scripts/e2e-stack.sh down
```

That stack uses server port `18082`, mock LLM `18090`, DSH Web `3082`, and the
`waystation_v1` database on the development PostgreSQL instance. `make e2e`
does not start it for you. `make chaos`, `make e2e-soak`, `make e2e-perf`, and
`make audit` are additional checks against the same isolated stack.

## CI and release automation

| Workflow | Trigger | What it does |
| --- | --- | --- |
| `.github/workflows/ci.yml` | Push to `main`, pull request, manual | `check` (repository/version/protocol, Go tests/vet, TypeScript checks/tests against a PostgreSQL service), `docker-smoke` (build the image, Compose up, `/readyz`, `/healthz`, register and pairing-code probe), and Go cross-builds for five targets: `windows/amd64`, `darwin/amd64`, `darwin/arm64`, `linux/amd64`, `linux/arm64` |
| `.github/workflows/release.yml` | Manual dispatch with a tag, or a pushed `v*` tag | Validates that `version.json` equals the tag, runs `make check`, builds server and Connector binaries for six `GOOS`/`GOARCH` targets (adding `windows/arm64` to the CI matrix), writes `artifact-manifest.json` and `SHA256SUMS`, and creates a **draft** GitHub release |
| `.github/workflows/desktop-mobile.yml` | Manual dispatch (`both`, `windows`, or `android`) | Windows Tauri build and an arm64 Android APK preview; artifacts are unsigned (Windows) or debug-signed (Android) |

The release job requires `docs/releases/<tag>.md` and uses it as the release
body. It fails if the file is missing.

**The public CI does not run the Playwright E2E suite.** Those tests need the
isolated stack above, a mock harness, and ports that are not part of the CI
service container. Run them locally or on a dedicated test machine.

**Desktop packaging is manual.** There is no macOS CI job; the desktop-mobile
workflow builds Windows and Android artifacts on demand, and macOS builds are
produced locally. Those artifacts are unsigned or debug-signed and are not
attached to the draft release automatically.

## Release procedure

1. Bump `version.json` and the mirrored literals named under
   [Version policy](#version-policy); verify with `make version-check`.
2. Add `docs/releases/vX.Y.Z.md` with the release notes and upgrade warnings.
   The release workflow reads exactly that path.
3. Run `make check` (and the E2E suite if the change touches sessions,
   transport, or the Connector).
4. Commit the bump, tag the commit `vX.Y.Z`, and push the tag. Alternatively
   dispatch `release.yml` with the tag and optional pre-release flag.
5. The workflow re-runs checks, builds binaries for the six targets, generates
   the manifest and checksums, and opens a draft release. Review the assets and
   publish.
6. Build desktop and Android artifacts separately with the manual
   `desktop-mobile.yml` workflow (or locally); sign them before distributing
   beyond testers.
7. Deploy the server and the client from the same tag: the client is served by
   the server and the two are released as a compatible pair.

## Code conventions

- Go: standard formatting, small packages, errors wrapped with context; keep
  provider-specific behavior in the Connector, not in the Server or UI.
- TypeScript/React: `client-core` stays React-free; UI work integrates with the
  stock DSH client through `aw.services`.
- Commits: Conventional Commits (`feat(server): ...`, `fix(client): ...`).
- Do not commit secrets, production hostnames, user data, generated
  installers, or build artifacts.
