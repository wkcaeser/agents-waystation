# Vendored DSH Web client (0.2.2-rc.1)

This directory mirrors the MIT-licensed DeepSeek Harness browser client that the
fused client is built from. Nothing here is fetched at runtime; the installed DSH
is never read by the product.

## Layout

| Path | Contents |
| --- | --- |
| `VERSIONS.json` | Every package: name, version, registry, tarball sha512, unpacked size, mirror path, one-line purpose. Also the shipped built shell hashes and the deferred package list. |
| `packages/<unscoped-name>/` | npm tarball contents: `package.json`, `lib/`, `lib/types/`, `locale/`, `LICENSE`. Client bundles are the package's `dsh.client` entry (`lib/client.js` unless `VERSIONS.json` says otherwise). |
| `web-shell/` | The built browser shell served by DSH 0.2.2-rc.1: boot kernel (`AppWebEntry`), the 11-word platform module table (React 18.3.1, Cordis 4.1.0, zod 4.4.3, TanStack virtual 3.14.10, store/slots/primitives/dockkit), and its CSS. Hashes are in `VERSIONS.json`. |
| `web-shell/langs/`, `web-shell/fonts/` | The shell's *lazy* assets: 59 shiki grammar chunks imported as `./langs/<name>-<hash>.js` and the 22 KaTeX `woff2` files its CSS references. Recorded as a separate `builtArtifacts` entry in `VERSIONS.json`. Missing them makes a code block's lazy import hit the SPA fallback and fail the whole client. |
| `patches/` | The **only** allowed channel for changes to vendored code (see below). Currently empty. |

The directory is deliberately not named `dist/` (the repo `.gitignore` drops
that name). No `.tgz` files are committed.

## Where the two halves come from

- `packages/*` are `npm pack @deepseek-ai/<pkg>@0.2.2-rc.1` from the npmmirror
  registry (tarball sha512 recorded in `VERSIONS.json`).
- `web-shell/*` are the immutable browser artifacts the installed DSH release
  served at `assets/index-*.js` and `assets/vendor-*.js` (release commit
  `16e0a0c`, version `0.2.2-rc.1`). They are vendored because the npm source
  packages are unbundled ESM whose upstream devDependencies (`zustand`, `immer`,
  `shiki` language packs, `use-sync-external-store`, …) are not published as
  runtime dependencies, so a source rebuild needs that whole tail. W2 may either
  keep using this shell or rebuild from `packages/dsh-client-web` + the platform
  packages once the dependency tail is pinned; both must keep the same 11-word
  platform table.

  `web-shell/langs/*.js` and `web-shell/fonts/*.woff2` are that shell's lazily
  loaded assets, mirrored from the installed `@deepseek-ai/dsh-web-frontend`
  `dist/assets` tree. Their content-hashed names are stable across the
  0.2.2-rc.* releases, so the 0.2.2-rc.5 copies match this shell byte for byte.
  Source maps are not mirrored.

## Boot contract used by the spike

`src/apps/client/spike/` is the reference implementation of the no-host boot:

1. `index.html` inlines the `window.__ModuleLoader__` queue facade (copied from
   the DSH-served `index.html`), preloads
   `plugins/@deepseek-ai/dsh-client-modules/client.js`, and defines our own
   `window.__DSH_BOOT__` graph.
2. The vendored shell module boots that graph through the real Cordis loader.
3. A normal graph entry (`aw.spike.fake-services`) provides the services a host
   would feed (`sessions`, `workspaces`, `remote`, `remote.directoryPicker`,
   `configForms`, `remoteAccess`, plus the `remoteAccess` keyed slot hook).
4. `ui-workspace`/`ui-sidebar` render the session list from the fake `sessions`
   store; no `fetch`, WebSocket, worker, or filesystem access exists.

## Upgrade procedure

1. Pick the DSH release and update every `@deepseek-ai/*` package version; re-run
   the `npm pack` mirror (`VERSIONS.json` is generated, not hand-edited).
2. Re-copy `web-shell/` from the same release and update its sha256 entries.
3. Replay `patches/*.patch` in filename order; a patch that no longer applies is
   a **stop** — never hand-merge vendored code.
4. `node src/apps/client/spike/assemble.mjs` and re-run the spike acceptance
   (headless browser, screenshot, zero fatal boot audit).
5. Run the client AC suite, attach evidence, and land one explicit upgrade PR.
   Runtime drift (letting an installed DSH change the client) is not allowed.

## Patch rules

- Any change under `packages/` or `web-shell/` must exist as
  `patches/NNNN-<slug>.patch` with a header stating **why** and the **upstream
  behavior** it changes. Inline edits without a patch are a violation
  (ADR-0018 Compliance).
- Patches must be minimal and reversible; generated artifacts are regenerated,
  never patched in place, except when a patch is the documented delivery form.
- Each patch records the file path relative to this directory and the package
  version it was authored against.

## License

All mirrored packages are MIT (per-package `LICENSE` kept beside `lib/`). The
built shell is MIT code from the same release. Root `THIRD_PARTY_NOTICES.md`
carries the registry summary; ADR-0018 records the maintenance obligation.
