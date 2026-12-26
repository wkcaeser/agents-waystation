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
| `src/services/server/internal` | Config, auth, HTTP API, WebSocket transport, event log/window storage, queue, attachments, Web Push, login portal |
| `src/services/server/internal/migrations` | Embedded PostgreSQL migrations, applied at startup |
| `src/services/connector/cmd/waystation-connector` | Connector entry point |
| `src/services/connector/internal` | Native Store/Harness resolver, drivers (Codex/Claude/DSH/ACP/Web/Desktop bridge), scanners, ingest, outbox, host metrics and host files |
| `src/packages/protocol/proto` | Protobuf definitions for the v2 protocol |
| `src/packages/protocol/gen` | Generated Go and TypeScript bindings (tracked) |
| `src/packages/client-core` | WTP v2 event log, fold, sync controller and socket; platform contract shared with the shell |
| `src/apps/client/src` | `aw.services` integration layer (`aw-services.client.ts` entry plus `aw-services/` modules), DSH session contract, services, DSH event mapping and Waystation surfaces |
| `src/apps/client/vendor/dsh` | Vendored DeepSeek Harness Web 0.3.0-rc.3 packages, web shell and recorded patches |
| `src/apps/shell-desktop/src-tauri` | Tauri Rust host, window/tray code, desktop Connector sidecar |
| `src/apps/client/connect.html`, `shell.html`, `settings.html` | Shell-only Connect screen, frameless title bar, local settings |
| `deploy/` | Single-node and production Compose files, installers, Dockerfiles |
| `e2e/v2` | Playwright integration tests and global setup/teardown |
| `scripts/` | `check_repo.py`, `check-connect-oauth.mjs`, `version.py`, `vendor-dsh.mjs`, `check-vendor-integrity.mjs`, `aw-boot-audit.mjs`, `test-build-budget.mjs`, `build-sidecar.sh`, `android-patch-manifest.mjs`, `e2e-stack.sh`, artifact manifest helper |

## Build

### Web client

```bash
pnpm install --frozen-lockfile
pnpm --filter @waystation/client build
```

`src/apps/client/build.mjs` produces a self-contained static bundle in
`src/apps/client/dist` with esbuild. There is **no Vite step** and no Node
runtime in the product. The build emits `index.html` with the `__DSH_BOOT__`
graph, one `plugins/<id>/` package per DSH graph package, the `aw.services` and
gateway-shim bundles, `shell/` assets, `connect.html`, `shell.html`,
`settings.html`, `client-config.js`, `sw.js` and `icon.png`. It reports entry
counts, gzip sizes and the 2 MB first-screen budget summary. A production build
exits non-zero when the first-screen gzip total (HTML + shell + eager plugins)
exceeds 2 MB; pass `--allow-budget-overrun` only for an intentional, reviewed
increase. `--dev` builds report an overrun as a warning but never fail.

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
rebuild: there is no client dev server. The Go release binaries do not embed
the web client; Compose images build and include it, while native binary
deployments must build and deploy `dist` from the same tag and point
`WAYSTATION_WEB_DIR` at it.

The DSH web shell and browser packages under `src/apps/client/vendor/dsh/` are
mirrored from npm. The checked-in tree is authoritative for builds, and
`VERSIONS.json` records the exact release (0.3.0-rc.3), tarball hashes and shell
assets. Recreate it (including the patches under `vendor/dsh/patches/`) with:

```bash
node scripts/vendor-dsh.mjs --version 0.3.0-rc.3
```

The mirror script applies `patches/*.patch` automatically in filename order
after mirroring; `--patches-only` reapplies them to an existing tree and `--out`
targets a scratch directory. It also writes `vendor/dsh/INTEGRITY.json`, the
SHA-256 manifest of the final patched tree under `packages/` and `web-shell/`.
Every build verifies the checked-in tree against that manifest offline and
refuses to build on a mismatch; `make check-vendor` runs the same check, and
`make check-vendor-replay` re-mirrors the pinned npm release and replays the
patches into a temporary directory for a network-backed end-to-end check. See
`src/apps/client/vendor/dsh/README.md` for the mirror and patch policy; never
edit a mirrored package outside a recorded patch file or after the integrity
manifest is written. The client boot audit serves a built `dist` against a mock
API and opens
`/?bootAudit=1` in Playwright to report entry activation, boot errors, mounted
slots and root-UI rendering. With `?bootAudit=1` the page exposes the
`aw.services` Cordis context (`__AW_CTX__`), and the audit waits for that
context and its entry fibers to settle instead of sampling too early:

```bash
node scripts/aw-boot-audit.mjs --dist src/apps/client/dist
```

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
| `make check` | Repository/Connect-PKCE checks, artifact-manifest tests, vendor integrity (offline), first-screen budget-gate tests, version check, buf lint plus generated-code drift, Go tests/vet, TypeScript typechecks and Vitest suites |
| `make test` | Go tests/vet plus TypeScript typecheck and unit tests |
| `make test-race` | Go tests with the race detector; pass `WAYSTATION_TEST_DB_URL` for database-backed tests |
| `make check-vendor` | Verify the vendored DSH tree against `vendor/dsh/INTEGRITY.json` (offline) |
| `make check-vendor-replay` | Mirror the pinned DSH release from npm into a temp directory, replay patches and verify against the committed manifest (network; no repo writes) |
| `make check-boot` | Production client build followed by the Playwright boot audit (needs Chromium) |
| `make build` | Server, Connector and web client |
| `make db-up` / `make db-down` | Start/stop development PostgreSQL and Redis |
| `make dev-server` / `make dev-connector` | Run the server or Connector with values from `.env` |
| `make protocol` | Regenerate Protobuf Go and TypeScript bindings |
| `make protocol-check` | Run buf lint and fail when generated bindings drift |
| `make version-check` | Compare `version.json` with every mirrored version literal |
| `make fmt` | `gofmt` and `buf format` |
| `make e2e` | Playwright suite against a running isolated stack |
| `make e2e-perf`, `make e2e-soak`, `make chaos`, `make audit`, `make drill-rollback` | Maintainer checks against the isolated stack |
| `make v2-probe` | Developer probe for the v2 protocol |
| `make desktop-sidecar` / `make desktop-build` | Build the Connector sidecar / the desktop app; see [Desktop app](desktop.md) |
| `make docker-up` / `make docker-down`, `make docker-logs`, `make docker-prune` | Single-node Docker Compose deployment helpers |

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

`version.json` is the single release source for the version, channel and
protocol:

```json
{ "version": "0.1.3", "channel": "preview", "protocol": "2" }
```

`python3 scripts/version.py --check` (also part of `make check`) requires these
literals to match it:

- `src/apps/shell-desktop/src-tauri/tauri.conf.json` (`version`)
- `src/apps/shell-desktop/src-tauri/Cargo.toml` (`package.version`)
- `src/services/connector/internal/version.go` (`ConnectorVersion`)
- `src/apps/client/src/aw-services/brand.ts` (`BRAND_VERSION`)

The Android `versionCode` is derived in CI as
`major * 1_000_000 + minor * 1_000 + patch`, which is `1003` for `0.1.3`. It
must never decrease: Android rejects an upgrade whose `versionCode` is lower
than the installed APK's.

Those files are consumed by Tauri, Cargo, the Connector binary and the client;
run `make version-check` after any bump and let it name the files that still
drift. `make version-check` also runs the version-check unit tests. Read
`version.json` for the current values; the examples in this guide use `0.1.3`.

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
| Repository, version, protocol | `make check` | Runs `scripts/check_repo.py`, the artifact-manifest tests, the Connect Google hand-off check, `make check-vendor`, the first-screen budget-gate tests, `version-check`, `protocol-check`, and then `make test` |
| Go | `go test ./src/services/server/...` and `go test ./src/services/connector/...` | `make test` also runs `go vet` in both modules; database tests need `WAYSTATION_TEST_DB_URL`; `make test-race` runs the same suites with the race detector |
| TypeScript | `make test` | Typechecks the protocol bindings, client-core and client, then runs the client-core and client Vitest suites (including search, push settings, routing/URL sync, slot lifecycle, accessibility and fatal-connection tests) |
| Client boot audit | `node scripts/aw-boot-audit.mjs` or `make check-boot` | Boots the built dist against a mock API and checks entry activation, boot errors and mounted slots; CI runs desktop and phone viewports |
| Vendor integrity | `make check-vendor` / `make check-vendor-replay` | Offline final-tree hash check; network mirror + patch replay into a temp directory |
| Integration / E2E | `make e2e` | Playwright suite in `e2e/v2`; requires the isolated stack described below and `e2e/README.md` |
| Platform smoke | Manual | Desktop on Windows/macOS and Android on an emulator or device; not covered by the public CI |

The Playwright suite needs an isolated server, Connector, mock LLM and DSH Web:

```bash
pnpm install --frozen-lockfile
pnpm --filter @waystation/client build
./scripts/e2e-stack.sh reset
WAYSTATION_MOCK_HARNESS=1 ./scripts/e2e-stack.sh up
make e2e
./scripts/e2e-stack.sh down
```

That stack uses server port `18082`, mock LLM `18090`, DSH Web `3082`, the
`waystation_v1` database on the development PostgreSQL instance and Redis DB
`2`. `make e2e` does not start or stop it. `scripts/e2e-stack.sh` locates the
Compose `postgres` and `redis` containers by service label; set
`E2E_DB_CONTAINER` / `E2E_REDIS_CONTAINER` when discovery fails or those
containers have non-standard names. The SQL-assisted specs
(`long-giant-turn-load-earlier` and `phone-queue-failed`) and helper scripts
read `E2E_DB_CONTAINER` directly (default `waystation-postgres`). The giant-turn
load-earlier spec is part of the default suite and needs no environment switch.

`make e2e` does not start the stack for you. `make chaos`, `make e2e-soak`,
`make e2e-perf`, `make audit` and `make drill-rollback` are additional checks
against the same isolated stack. The stack passes
`WAYSTATION_MOCK_HARNESS` from the caller (default `0`; export
`WAYSTATION_MOCK_HARNESS=1` to expose the deterministic mock harness), and
defaults `WAYSTATION_MOCK_STEER=1` and `WAYSTATION_MOCK_SLOW_MS=15000` for its
mock steering and 15-second slow turns.

## CI and release automation

| Workflow | Trigger | What it does |
| --- | --- | --- |
| `.github/workflows/ci.yml` | Push to `main`, pull request, manual | `check` (repository/version/protocol, vendor integrity, budget-gate tests, Go tests/vet, TypeScript checks/tests against a PostgreSQL service), `race` (Go race tests with PostgreSQL), `boot-audit` (production client build plus Playwright boot audits at desktop and phone viewports), `vendor-replay` (npm mirror and patch replay into a temp dir), `docker-smoke` (build the image, Compose up, `/readyz`, `/healthz`, register and pairing-code probe), and Go cross-builds for five targets: `windows/amd64`, `darwin/amd64`, `darwin/arm64`, `linux/amd64`, `linux/arm64` |
| `.github/workflows/release.yml` | Pushed `v*` tag (forced tag updates are skipped), or manual dispatch with `tag`, optional `prerelease` and `build_only` | Validates that `version.json` equals the tag, runs `make check` against PostgreSQL, builds Server and Connector binaries for six `GOOS`/`GOARCH` targets (12 Go binaries, adding `windows/arm64` to the CI matrix), writes `artifact-manifest.json` and `SHA256SUMS`, and creates a **draft** GitHub release; `build_only` stops without creating the release |
| `.github/workflows/e2e.yml` | Manual dispatch only | Runs the full Playwright `e2e/v2` suite on the self-hosted `waystation-e2e` runner (or a focused `specs` list); requires Docker Compose, built client, installed DSH with web/headless profiles, and `codex`/`claude` on `PATH` |
| `.github/workflows/desktop-mobile.yml` | Manual dispatch (`all`, `both`, `windows`, `android`, or `macos`) | Windows NSIS (x64), macOS arm64 (dmg/app), and arm64 Android Tauri builds uploaded as workflow artifacts (`waystation-windows`, `waystation-macos-arm64`, `waystation-android-preview`); unsigned (Windows/macOS) or signed with the shared preview (debug) keystore (Android); **not** attached to a release automatically |
| `.github/workflows/codeql.yml` | Push to `main`, pull request, weekly schedule | CodeQL analysis for Go and JavaScript/TypeScript with the vendored DSH tree ignored |

The release workflow's draft job requires `docs/releases/<tag>.md` (including
the `v`, for example `docs/releases/v0.1.2.md`) and uses it as the release body.
It fails if the file is missing.

**The public pull-request CI does not run the full Playwright E2E suite.** It
does run the offline boot audit inside the `boot-audit` job. The full
`e2e/v2` suite needs the isolated stack above, a mock harness and real DSH,
Codex and Claude installations, so it runs only through the manual `e2e.yml`
workflow on the self-hosted `waystation-e2e` runner or locally.

**Desktop packaging is manual.** The `desktop-mobile.yml` workflow builds
Windows, macOS and Android artifacts on demand (`all` and `both` build all three
jobs), unsigned (Windows/macOS) or signed with the shared preview (debug)
keystore (Android). They are uploaded as workflow artifacts and are never
attached to a release automatically.

### Published release assets

Every published release carries the same asset set, all built from the release
tag commit:

| Artifact | Count | Built by |
| --- | --- | --- |
| Go binaries: `<os>-<arch>_waystation-server[.exe]` and `<os>-<arch>_waystation-connector[.exe]` for `linux`, `darwin` and `windows` × `amd64` and `arm64` | 12 | `release.yml` |
| Windows installer `waystation-<version>-x64-windows-setup.exe` (per-user NSIS, unsigned) | 1 | `desktop-mobile.yml` (`windows` target) |
| Android APK `waystation-<version>-arm64-android.apk` (arm64, signed with the shared preview debug keystore) | 1 | `desktop-mobile.yml` (`android` target) |
| `artifact-manifest.json` and `SHA256SUMS` covering the 14 artifacts above | metadata | `scripts/artifact_manifest.py` |

- **Same commit.** Build every artifact from the release tag. The manifest
  records the commit in `gitSha`; a package built from another commit is not
  part of the release. Dispatch `desktop-mobile.yml` on the release tag (or
  otherwise confirm the run's commit).
- **Draft first.** `release.yml` creates a draft release containing the 12 Go
  binaries plus a manifest and checksums covering those 12. It does not build
  the Windows installer or Android APK. Review the draft before publishing.
- **Attach the packages.** Download the `waystation-windows` and
  `waystation-android-preview` workflow artifacts from the same-tag run, extract
  the NSIS installer and signed APK, and rename them to the published names
  above (the workflow artifacts keep their original names).
- **Not published:** the macOS arm64 dmg/app from `desktop-mobile.yml` is a
  workflow artifact only; there is no published macOS package. The Android APK
  uses the shared preview (debug) keystore and is not a production-signed
  distribution. If that preview signing key changes between releases, call out
  the required uninstall-before-install step in the release notes.
- **Checksum all 14.** Place all 14 files in one staging directory, then
  regenerate and verify the manifest and checksums:

```bash
TAG="$(git describe --tags --exact-match HEAD)"   # run on the release tag
python3 scripts/artifact_manifest.py \
  --version "$(python3 -c 'import json; print(json.load(open("version.json"))["version"])')" \
  --component bundle --os multi --arch multi \
  --git-sha "$(git rev-parse "${TAG}^{commit}")" \
  --out-dir staging staging
( cd staging && sha256sum -c SHA256SUMS )
```

The regenerated manifest must list all 14 files and record the tag commit in
`gitSha`. Upload the two packages and replace the manifest and checksum files on
the draft (for example with `gh release upload "$TAG" ... --clobber`), then
verify the draft's asset list before publishing.

## Release procedure

1. Prepare and verify the release commit. Bump `version.json` and the mirrored
   literals named under [Version policy](#version-policy), add or update
   `docs/releases/vX.Y.Z.md` with the release notes and upgrade warnings, and
   ensure the architecture and changelog updates are included. Verify with
   `make version-check`, then run `make check` (and the E2E suite if the change
   touches sessions, transport or the Connector).
2. Commit the release, tag it `vX.Y.Z`, and push the tag. Alternatively dispatch
   `release.yml` with the tag on that commit; use `prerelease` to mark the GitHub
   release as a pre-release and `build_only` to validate and build without
   creating a release. Forced tag updates are skipped.
3. Wait for the release workflow. It re-runs checks, verifies that `version.json`
   equals the tag, builds the 12 Go binaries, writes the initial manifest and
   checksums, and opens the draft with the release notes.
4. Dispatch `desktop-mobile.yml` on the same tag/commit for `windows` and
   `android` (or `all`/`both` if macOS is also wanted). Download the resulting
   workflow artifacts and stage the Windows NSIS installer and arm64 Android APK
   under the published asset names.
5. Complete the draft using the [published release assets](#published-release-assets):
   add the two packages, regenerate `artifact-manifest.json` and `SHA256SUMS`
   over all 14 files with the same version and tag commit, verify
   `sha256sum -c SHA256SUMS`, review the asset list and release notes, then
   publish. Do not publish a draft that contains only the 12 Go binaries.
6. Deploy the Server and web client from the same release tag; refresh clients
   after the Server is healthy. Use the same release's Connector binaries for
   Hosts, and install new desktop packages when their bundled Connector sidecar
   or native shell changed. Android loads the Server's web client and needs a
   new APK only when its native shell changed. Standalone Go binaries do not
   bundle the web client, so a native deployment also needs the same-tag client
   build in `WAYSTATION_WEB_DIR`.

## Code conventions

- Go: standard formatting, small packages, errors wrapped with context; keep
  provider-specific behavior in the Connector, not in the Server or UI.
- TypeScript/React: `client-core` stays React-free; UI work integrates with the
  stock DSH client through `aw.services`.
- Commits: Conventional Commits (`feat(server): ...`, `fix(client): ...`).
- Do not commit secrets, production hostnames, user data, generated
  installers, or build artifacts.
