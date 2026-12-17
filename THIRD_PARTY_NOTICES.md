# Third-Party Notices

Agents Waystation is MIT-licensed (see [LICENSE](LICENSE)). It depends on
third-party packages whose licenses remain with their authors, and it
redistributes two sets of third-party source files: the vendored DeepSeek
Harness web client and the vendored Tauri Google auth plugin (both described
below). This file summarizes those components and how to reproduce the full
list. It is not a replacement for the license texts shipped by each package;
downstream redistributors must include them.

## JavaScript / TypeScript

The committed `pnpm-lock.yaml` resolves the workspace and its transitive
dependencies under several license families. The exact package set and counts
change with the lockfile, so they are not duplicated here; run the command below
for the authoritative current list.

| License | Examples |
| --- | --- |
| MIT | `react`, `react-dom`, `esbuild`, `tailwindcss`, `vite`, `vitest`, `@tailwindcss/vite`, `@vitejs/plugin-react`, `@types/react`, `@types/react-dom`, `@waystation/*` workspace links |
| Apache-2.0 | `typescript`, `@bufbuild/protoc-gen-es`, `@bufbuild/protoplugin`, `@playwright/test`, `playwright`, `playwright-core` |
| Apache-2.0 OR MIT | `@tauri-apps/cli` and its platform binaries |
| ISC | `graceful-fs`, `picocolors` |
| MPL-2.0 | `lightningcss` and its platform binaries (build tooling) |
| BSD-3-Clause | `source-map-js` |
| Apache-2.0 AND BSD-3-Clause | `@bufbuild/protobuf` |

Reproduce from the repository root:

```bash
pnpm install --frozen-lockfile
pnpm licenses list --json
```

`pnpm licenses list` reads the store index for the installed lockfile. On a fresh
machine or an empty pnpm store it can fail with
`ERR_PNPM_MISSING_PACKAGE_INDEX_FILE`; run `pnpm install --frozen-lockfile` first
(the command above already does). MPL-2.0 is currently limited to build tooling
and is not part of the shipped runtime bundle.

## Go

Direct modules, by module (from `src/services/server/go.mod`,
`src/services/connector/go.mod`, and `src/packages/protocol/go.mod`). Each
module's `go.sum` pins the exact version of every direct and transitive
dependency.

| Module | Used by | License |
| --- | --- | --- |
| `github.com/coder/websocket` | server, connector | ISC |
| `github.com/SherClockHolmes/webpush-go` | server | MIT |
| `github.com/coreos/go-oidc/v3` | server | Apache-2.0 |
| `github.com/golang-jwt/jwt/v5` | server | MIT |
| `github.com/google/uuid` | server, connector | BSD-3-Clause |
| `github.com/jackc/pgx/v5` | server | MIT |
| `github.com/redis/go-redis/v9` | server | BSD-2-Clause |
| `golang.org/x/crypto`, `golang.org/x/oauth2` | server | BSD-3-Clause |
| `google.golang.org/protobuf` | all three modules | BSD-3-Clause |
| `github.com/fsnotify/fsnotify` | connector | BSD-3-Clause |
| `github.com/gofrs/flock` | connector | BSD-3-Clause |
| `github.com/klauspost/compress` | connector | BSD-3-Clause |
| `github.com/shirou/gopsutil/v4` | connector | BSD-3-Clause |
| `github.com/t4wefan/meshcall/meshcall-go` | connector | MIT |
| `modernc.org/sqlite` | connector | BSD-3-Clause |

Transitive modules (for example `modernc.org/libc`, `modernc.org/mathutil`, and
`golang.org/x/sys`) carry their own BSD-3-Clause or MIT licenses. Reproduce the
complete module list and inspect the license file in the module cache:

```bash
(cd src/services/server && go list -m all)
(cd src/services/connector && go list -m all)
(cd src/packages/protocol && go list -m all)

go env GOMODCACHE   # each module directory contains its own LICENSE file
```

## Rust / Tauri

Direct crates in `src/apps/shell-desktop/src-tauri/Cargo.toml`:

| Crate | Used for | License |
| --- | --- | --- |
| `tauri`, `tauri-build` | desktop shell runtime and build script | MIT OR Apache-2.0 |
| `tauri-plugin-shell` | sidecar/process access | MIT OR Apache-2.0 |
| `tauri-plugin-opener` | external http(s) links via the system browser | MIT OR Apache-2.0 |
| `tauri-plugin-notification` | desktop notifications | MIT OR Apache-2.0 |
| `tauri-plugin-single-instance` | single-instance desktop behavior | MIT OR Apache-2.0 |
| `tauri-plugin-google-auth` | vendored native Google sign-in (0.5.1) | MIT |
| `serde`, `serde_json` | configuration and IPC serialization | MIT OR Apache-2.0 |
| `ureq` | desktop HTTP client | MIT OR Apache-2.0 |
| `winreg` | Windows registry access | MIT |
| `windows-sys` | Windows API bindings | MIT OR Apache-2.0 |

The vendored `tauri-plugin-google-auth` is a path dependency under
`src/apps/shell-desktop/src-tauri/plugins/tauri-plugin-google-auth/`; its own
direct crates (`thiserror`, `oauth2`, `open`, `url`, `uuid`) and all transitive
crates are resolved in the same lockfile.

**`Cargo.lock` is committed** at
`src/apps/shell-desktop/src-tauri/Cargo.lock`, so the full crate graph — direct
and transitive — is pinned for release builds. Regenerate the license report
after a dependency change:

```bash
cd src/apps/shell-desktop/src-tauri
cargo metadata --format-version 1
```

`cargo metadata` resolves the committed lockfile and lists every crate with its
`license` field; inspect the crate sources under `$CARGO_HOME/registry/src` for
the full license texts. Do not hand-edit `Cargo.lock`; update it with
`cargo update -p <crate>` (or a normal build) and commit the result.

## Vendored DeepSeek Harness web client

The vendored DeepSeek Harness (DSH) browser client under
[`src/apps/client/vendor/dsh/`](src/apps/client/vendor/dsh/README.md) is one of
the two third-party source sets redistributed in this repository. It is
committed rather than installed at build time, so it does not appear in
`pnpm-lock.yaml`. All mirrored packages and the built shell are MIT-licensed;
the bundled Montserrat fonts are SIL OFL-1.1.

| Component | Version | License | Source |
| --- | --- | --- | --- |
| 28 mirrored `@deepseek-ai/dsh-client-*` packages (modules, locale, resources, shortcuts, file-upload, ui-react, ui-slots, ui-primitives, ui-dockkit, ui-renderer, ui-theme, ui-layout, ui-context-menu, ui-session, ui-session-status, ui-responsive, ui-workspace, ui-sidebar, ui-sidebar-right, ui-conversation, ui-chat, ui-tool, ui-trajectory, ui-settings, ui-input-trigger, ui-approval, ui-attachment, ui-file-drag) | `0.3.0-rc.3` | MIT | npm `@deepseek-ai/*` tarballs from `https://registry.npmjs.org`; full list, registry, tarball sha512, sizes, and purposes in [`VERSIONS.json`](src/apps/client/vendor/dsh/VERSIONS.json) |
| Built web shell (`web-shell/index-DhwETCdw.js`, `web-shell/index-B-Ft6Qw2.css`, three `web-shell/fonts/montserrat-*.woff2` files and `web-shell/fonts/Montserrat-OFL.txt`) | `0.3.0-rc.3` | MIT (shell); OFL-1.1 (Montserrat fonts) | browser assets shipped in `@deepseek-ai/dsh-web-frontend@0.3.0-rc.3` `dist/assets`; hashed in `VERSIONS.json` |

Every mirrored package keeps its upstream `LICENSE` beside `lib/`, and the shell
keeps the release `LICENSE` in `web-shell/LICENSE`; the Montserrat font files
keep the OFL text in `web-shell/fonts/Montserrat-OFL.txt`. `VERSIONS.json`
records the sha512 of each package tarball, the sha256 of every built shell
asset it mirrors, and the stock graph roots/platform modules (including the
AW-owned `@deepseek-ai/dsh-api-gateway` shim, which is not a mirrored package).
The mirror is generated by `scripts/vendor-dsh.mjs`.

Libraries bundled inside the MIT-licensed shell or provided by the mirrored
client graph packages, all MIT: the shell statically links `@deepseek-ai/cordis`
4.2.1, `zod` 4.6.6, and `@deepseek-ai/dsh-client-store` 0.3.0-rc.3; the
`dsh-client-ui-react` package's chunks provide React 19.3.1, React DOM 19.3.1,
and TanStack Virtual 3.14.10. They are not separately packaged in this
repository; their upstream notices are covered by the shell license and the
upstream packages.

Upgrade and patch policy: [`src/apps/client/vendor/dsh/README.md`](src/apps/client/vendor/dsh/README.md).
Changes to vendored code are allowed only as files under
`src/apps/client/vendor/dsh/patches/` (three patches currently:
`0001-chunk-url-direct-package.patch` for `dsh-client-modules` single-package
chunk URLs, `0002-queue-failed-and-steer-gating.patch` for QueueDock failed
rows/Retry plus session-capability steering (Stop/cancel are not gated by
steering capability), and
`0003-aw-composer-placeholder.patch` for zh/en composer placeholders; 0003
depends on 0002 because both edit the same minified line), never as inline
edits. The mirror can be recreated, verified, and patched from the repository
root with:

```bash
node scripts/vendor-dsh.mjs --version 0.3.0-rc.3
# fetches the stock graph closure + shell, verifies npm sha512 integrity,
# writes VERSIONS.json, and applies patches/*.patch in filename order
```

`node scripts/vendor-dsh.mjs --patches-only` applies the committed patches to
an existing mirror without network access. A patch that does not apply stops
the script.

## Vendored Tauri Google auth plugin

`src/apps/shell-desktop/src-tauri/plugins/tauri-plugin-google-auth/` is a
vendored copy of `tauri-plugin-google-auth` 0.5.1 from
<https://github.com/Choochmeque/tauri-plugin-google-auth>, licensed MIT
(Copyright (c) 2025 Vladimir Pankratov). The shell uses it as a path dependency
for native Google sign-in; the upstream `LICENSE` is kept in the plugin
directory. Its direct and transitive Rust dependencies are pinned by
`src/apps/shell-desktop/src-tauri/Cargo.lock`.

## Assets and upstream references

- App icons and documentation screenshots are original project assets and contain
  no user data.
- Model output, prompt logs, and user content are never committed.
- No other third-party application source, research report, or design asset is
  redistributed in this repository.

## Release checklist

- [ ] Run `pnpm install --frozen-lockfile && pnpm licenses list --json` and
      refresh the JavaScript license table (note any new non-permissive
      license).
- [ ] Run `go list -m all` in all three Go modules and confirm every direct
      module's license.
- [ ] Regenerate and commit `src/apps/shell-desktop/src-tauri/Cargo.lock` if
      dependencies changed, then refresh the Rust table from `cargo metadata`
      and confirm the vendored `tauri-plugin-google-auth` LICENSE and version
      still match.
- [ ] Verify `src/apps/client/vendor/dsh/VERSIONS.json` still matches the
      mirrored release (28 packages and built shell assets), that every
      package and the shell have a `LICENSE` file, that
      `web-shell/fonts/Montserrat-OFL.txt` is present, and that
      `patches/*.patch` still applies in filename order (for example with
      `node scripts/vendor-dsh.mjs --patches-only` on a pristine mirror).
- [ ] Review the MPL-2.0 build-tooling packages and any new license before
      distributing binaries.
- [ ] Include this file and the upstream license texts in release archives where
      required.
- [ ] Re-run this checklist whenever a dependency, the lockfile, or the vendored
      client/plugin changes.
