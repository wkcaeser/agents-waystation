# Contributing to Agents Waystation

Thanks for considering a contribution. Agents Waystation is a developer preview
maintained by a very small team, so reviews and releases are best effort — but
every reproducible bug report, focused patch, and documentation fix helps.

## Start here

- Read [README.md](README.md) for what the project is and how it is deployed.
- Read [docs/architecture.md](docs/architecture.md) and
  [docs/development.md](docs/development.md) before changing internals.
- Security issues go through [SECURITY.md](SECURITY.md), never a public issue.
- Usage questions and ideas: [SUPPORT.md](SUPPORT.md).
- By participating you agree to the [Code of Conduct](CODE_OF_CONDUCT.md).
- Contributions are accepted under the project's MIT license (see
  [LICENSE](LICENSE)); every commit must be signed off (DCO, below).

For anything larger than a small fix, open an issue with the feature template
first so scope, behavior, and testing can be agreed before you write code.

For every functional change, maintain both documents in the same change:
update the affected section of the [current feature architecture](docs/architecture.md#current-feature-map)
to describe the resulting implementation, and add a dated entry to the
[Change Log](docs/CHANGELOG.md) explaining what changed and why. Update the
English and Simplified Chinese versions together, and keep the feature IDs in
both upgrade checklists aligned. Update the relevant test or manual check when
a contract changes. For changes to the
vendored DSH Web client, work through the
[DSH Web upgrade checklist](docs/DSH_WEB_UPGRADE_CHECKLIST.md) and include the
verification results and any untested platforms in the PR. Release notes under
`docs/releases/` remain separate from this engineering history.

## Prerequisites

| Tool | Version | Needed for |
| --- | --- | --- |
| Go | 1.27.3 (`go.work`, `.tool-versions`) | Server, Connector, protocol bindings |
| Node.js | 22+ (pinned `22.23.4` in `.node-version`) | Web client, tooling |
| pnpm | 10.15.0 (`packageManager` in `package.json`) | All JS/TS work |
| Docker with Compose v2 | current | Local PostgreSQL/Redis and the Compose smoke test |
| Python 3 | 3.x (standard library only) | Repository checks and version scripts |
| buf + `protoc-gen-go` | buf 1.50.0, `protoc-gen-go` v1.36.6 | Protocol changes; `make check` also runs `buf lint` and a generation-drift check, so you need them even when you did not touch a `.proto` file |
| Rust + Tauri 2 | current stable (optional) | Desktop and Android shells; Android builds also need the Android SDK/NDK and JDK 17 |

`protoc-gen-es` is installed into `node_modules/.bin` by `pnpm install`; the
protocol build puts it on `PATH`. Public CI pins Go `1.27.x`, Node 22, pnpm
10.15.0, buf 1.50.0, and `protoc-gen-go` v1.36.6.

## Quick development loop

```bash
pnpm install --frozen-lockfile

cp .env.example .env
# Edit .env: set WAYSTATION_SECRET to a random value of at least 32 characters,
# for example: openssl rand -hex 32
# The server refuses to start with the example value.

make db-up             # PostgreSQL on 127.0.0.1:55432, Redis on 127.0.0.1:56379
make build-client      # bundle the web client into src/apps/client/dist
make dev-server        # terminal 1: http://127.0.0.1:8080
make dev-connector     # terminal 2: run this host's Connector
```

Pair the Connector once before running it: create a pairing code in the web UI
(the API is `POST /api/v1/devices/pairing-code`), then

```bash
go run ./src/services/connector/cmd/waystation-connector pair --pair-code <code>
```

**There is no Vite dev server and no `make dev-client` target.** The client is a
static esbuild bundle built by `src/apps/client/build.mjs`; the Go server serves
it from `WAYSTATION_WEB_DIR` (default `src/apps/client/dist`) at `/`. After
editing client code, re-run `make build-client` and refresh the page. There is
no watch mode. `pnpm --filter @waystation/client build:dev` produces a dev bundle
in `src/apps/client/dist-dev` if you want one; point `WAYSTATION_WEB_DIR` at it
to serve it. The desktop and Android shells consume the same bundle.

If you want to stop the local containers, run `make db-down`; PostgreSQL data
survives in the Compose volume, and `make db-up` brings the same data back. To
start from an empty database, remove the volume explicitly.

## Checks and tests

`make check` is the required gate before opening a pull request. It runs:

1. `python3 scripts/check_repo.py` — required files exist, retired documentation
   trees are gone, every relative Markdown link resolves, no secret-looking
   strings are committed.
2. `python3 scripts/test_artifact_manifest.py` — release artifact manifest tests.
3. `node scripts/check-connect-oauth.mjs` — Connect page PKCE/Google hand-off
   regression checks (start URL, deep-link callback exchange, state/expiry
   rejection, cold-start storage and old-server fallback).
4. Vendor integrity — `make check-vendor` recomputes every file hash under
   `src/apps/client/vendor/dsh/{packages,web-shell}` and compares it with
   `vendor/dsh/INTEGRITY.json`. Never hand-edit the mirrored tree; change a
   recorded patch and regenerate.
5. First-screen budget gate — `node scripts/test-build-budget.mjs` checks the
   production build's 2 MB gzip gate and `--allow-budget-overrun` behavior.
6. Version consistency — `python3 scripts/version.py --check` and
   `python3 scripts/test_version.py` compare `version.json` with every mirrored
   manifest (see [Release process](#release-process)).
7. Protocol drift — `buf lint`, `buf generate`, and `git diff --exit-code` on
   `src/packages/protocol/gen`. Stale generated bindings fail the check; run
   `make protocol` and commit the result.
8. Go — `go test` and `go vet` for `src/services/server` and
   `src/services/connector`.
9. TypeScript — typecheck for `@waystation/protocol-bindings`,
   `@waystation/client-core`, and `@waystation/client`; Vitest for
   `client-core` and the client.

`make test` runs only steps 8 and 9 (Go tests/vet, TypeScript typecheck and
tests) when you want a faster inner loop. It does not replace `make check`.

Useful focused checks:

| Target | Effect |
| --- | --- |
| `make test-race` | Go suites with the race detector; set `WAYSTATION_TEST_DB_URL` so database tests run |
| `make check-vendor` | Offline verification of the vendored DSH tree against `INTEGRITY.json` |
| `make check-vendor-replay` | Mirror the pinned DSH release from npm into a temp directory, replay patches and verify (network; no repo writes) |
| `make check-boot` | Production client build plus the Playwright boot audit (needs Chromium) |

Database-backed Go tests use `WAYSTATION_TEST_DB_URL`; without it they skip the
database parts, which still counts as a pass. Start `make db-up` and export the
variable if you touched persistence code:

```bash
export WAYSTATION_TEST_DB_URL='postgresql://waystation:waystation_dev_password@127.0.0.1:55432/waystation?sslmode=disable'
```

### Integration stack

Realtime, queue, Connector, and client changes should be exercised against the
isolated integration stack (it uses its own database and ports and never touches
a real deployment):

```bash
./scripts/e2e-stack.sh reset
WAYSTATION_MOCK_HARNESS=1 ./scripts/e2e-stack.sh up
make e2e
./scripts/e2e-stack.sh down
```

The stack uses Server port `18082`, mock LLM `18090`, isolated DSH Web `3082`,
and the `waystation_v1` database on the development PostgreSQL/Redis instance.
`make e2e` does not start the stack for you. The mock harness enables steering
and uses 15-second slow turns by default (`WAYSTATION_MOCK_STEER=1`,
`WAYSTATION_MOCK_SLOW_MS=15000`). When the development PostgreSQL/Redis
containers do not use the default names, pass
`E2E_DB_CONTAINER`/`E2E_REDIS_CONTAINER` to `e2e-stack.sh` and
`E2E_DB_CONTAINER` to the Playwright run so the SQL-assisted specs (giant-turn
load-earlier and phone-width queue failures) can reach the test database.

See [e2e/README.md](e2e/README.md) for the ports, seeded sessions, and the
additional `make chaos`, `make audit`, `make e2e-perf`, and `make e2e-soak`
targets. **Public pull-request CI does not run the full Playwright E2E suite**
(it does run the offline boot audit); the full suite is available through the
manual `e2e.yml` workflow on the self-hosted `waystation-e2e` runner or
locally. Run it locally when your change affects the client, realtime
transport, or the host queue, and say in the PR that you did.

### Protocol changes

1. Edit the `.proto` files under `src/packages/protocol/proto/`.
2. Run `make protocol` to regenerate the Go and TypeScript bindings with the
   pinned `protoc-gen-go` and `protoc-gen-es`.
3. Commit the `.proto` change together with the generated files under
   `src/packages/protocol/gen/`. They are tracked; `make check` fails if the
   generated output is stale.
4. If the wire format changes, say so in the PR and describe the compatibility
   impact on Connectors and clients.

## Testing expectations

- Add or update unit tests for every behavior change. A bug fix needs a test
  that fails before the fix.
- Client changes should cover the relevant search, push-settings, routing/URL
  sync, slot-lifecycle, accessibility and connection-fatal paths as
  appropriate; reusable tests live next to the modules under
  `src/apps/client/src`.
- Database concurrency, subscription ordering, delivery and migration changes
  should be checked with `make test-race` as well as the normal suite.
- Realtime, queue, or client changes must run the integration stack above.
- Changes under `src/apps/client/vendor/dsh` must be expressed as patches and
  verified with `make check-vendor`; use `make check-vendor-replay` before
  adopting a new DSH release.
- Mocks are not verification. State honestly which operating systems, devices,
  shells, and real harnesses you exercised, and which you did not (see the PR
  template's "not verified" line).
- Do not paste tokens, pairing codes, private hostnames, or user content into
  issues, PRs, or committed fixtures.

## Pull requests

- Keep one pull request focused on one behavior. Split refactors, formatting,
  and behavior changes.
- Describe **what changed, why, how it was verified, and what was not verified**
  (OS, harness, credentials, real devices).
- Update the relevant documentation for user-visible changes.
- Update or add tests; `make check` must pass.
- No secrets, no production addresses, no generated artifacts (build outputs,
  test reports, screenshots of real data), and no unrelated formatting churn.

Commit messages follow Conventional Commits in English, for example:

- `feat(server): add one-time pairing codes`
- `fix(client): keep the last turn open during reconnect`
- `docs: explain Connector server URL precedence`

Each commit must be signed off, which certifies the
[Developer Certificate of Origin 1.1](https://developercertificate.org/):

```bash
git commit -s -m "feat(server): add one-time pairing codes"
```

A maintainer may ask you to amend commits that are missing the sign-off.

AI-assisted contributions are welcome. If AI tools produced a material part of
the change, disclose that in the PR description and confirm you have reviewed,
understood, and verified the result yourself; you remain responsible for it.

## Review process

- A maintainer aims to respond within about 7 days. This is best effort: the
  project currently has one maintainer.
- Review covers correctness, security, tests, docs, and scope. Expect questions
  about failure modes and rollback.
- Accepted changes are squash-merged; `main` keeps a linear history and is
  protected by required CI. Direct pushes to `main` are not permitted.
- A PR may be closed if it is out of scope or unmaintainable; discuss the design
  in an issue first to avoid that outcome.

See [MAINTAINERS.md](MAINTAINERS.md) for how decisions and releases are made.

## Release process

This is the short version for contributors; maintainers do the actual release.
The full workflow, commands and verification steps are in
[Development](docs/development.md#release-procedure).

- `version.json` is the source of truth for the app version, channel and
  protocol (currently `0.1.2` preview, protocol `2`). Mirrored literals must
  match it, and `make check` enforces them:
  - `src/apps/shell-desktop/src-tauri/tauri.conf.json`
  - `src/apps/shell-desktop/src-tauri/Cargo.toml`
  - `src/services/connector/internal/version.go` (`ConnectorVersion`)
  - `src/apps/client/src/aw-services/brand.ts` (`BRAND_VERSION`)
- Add release notes at `docs/releases/<tag>.md` (including the `v`; for example
  `docs/releases/v0.1.2.md`). The release workflow's draft job refuses to run
  without that file and uses it as the release body.
- Pushing a `v*` tag triggers `.github/workflows/release.yml` (forced tag
  updates are skipped); maintainers can also dispatch the workflow with `tag`,
  optional `prerelease` and `build_only` inputs. The workflow checks that
  `version.json` equals the tag, runs `make check` against PostgreSQL, builds
  the 12 Go binaries (Server and Connector for `linux`/`darwin`/`windows` ×
  `amd64`/`arm64`), generates `artifact-manifest.json` and `SHA256SUMS` for
  those binaries, and creates a **draft** GitHub release. `build_only` stops
  after validation and builds.
- The 12 Go assets are named `<os>-<arch>_waystation-server[.exe]` and
  `<os>-<arch>_waystation-connector[.exe]` for `linux`/`darwin`/`windows` ×
  `amd64`/`arm64`. The Windows installer
  (`waystation-<version>-x64-windows-setup.exe`, per-user NSIS, unsigned) and
  Android APK (`waystation-<version>-arm64-android.apk`, arm64, signed with the
  shared preview/debug keystore) come from the manual
  `.github/workflows/desktop-mobile.yml` workflow, not from the tag.
- **Published asset policy:** a complete release carries 14 artifacts — the 12
  Go binaries, the Windows NSIS installer and the Android APK — all built from
  the same release tag commit. The draft from `release.yml` initially has only
  the 12 Go binaries plus a manifest and checksums covering them. Build the
  Windows and Android packages from that same tag/commit, attach them to the
  draft, regenerate `artifact-manifest.json` and `SHA256SUMS` so they cover all
  14 artifacts, verify the checksums and `gitSha`, review the draft, and publish
  it. Do not publish a draft that lacks either package. The macOS arm64 build
  from the manual workflow is a workflow artifact and is not part of the
  published set.
- Deploy the Server and the web client from the same commit: the client is
  served by the Server and the two are released as a compatible pair. Use the
  same release's Connector binaries for Hosts, and reinstall the desktop package
  only when its bundled Connector sidecar or the native shell changes.

## Security

Never report a vulnerability in a public issue, discussion, or pull request. Use
GitHub private vulnerability reporting as described in [SECURITY.md](SECURITY.md).

## Code of conduct

Participation is covered by [CODE_OF_CONDUCT.md](CODE_OF_CONDUCT.md). Report
concerns privately to `conduct@example.com`; reports are handled privately.
