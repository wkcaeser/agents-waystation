# Vendor patches

These patch files are the **only** allowed changes to the mirrored code under
`../packages/` and `../web-shell/`. They are committed beside the mirror and are
applied automatically, in filename order, by `scripts/vendor-dsh.mjs` after
every mirror (`git apply`); a patch that does not apply stops the script.

All patches are authored against DSH **0.3.0-rc.3** and carry `Subject`/`Why`/
`Upstream behavior changed`/`Apply from the repository root with`/`Authored
against` headers. See [`../README.md`](../README.md) for the full upgrade
procedure.

| Patch | Target (repo-root relative) | Why | Ordering |
| --- | --- | --- | --- |
| `0001-chunk-url-direct-package.patch` | `src/apps/client/vendor/dsh/packages/dsh-client-modules/lib/client.js` | The fused client serves each package as `plugins/<id>/client.js` (single-package URL, no `/??` combo route). The stock `chunkUrl()` only parses combo URLs; this patch resolves package-local chunks as siblings while preserving the stock combo path. | Applies to pristine 0.3.0-rc.3 on its own. |
| `0002-queue-failed-and-steer-gating.patch` | `src/apps/client/vendor/dsh/packages/dsh-client-ui-conversation/lib/client.js` | AW's inbox rows can carry `state: "failed"` with a short `lastError` and AW handles the `retry` queue action; stock 0.3 QueueDock ignores those and gates steering only by `subagent`/`running`. This adds failed-row status + Retry (plus `queue.retry`/`queue.failed`/`queue.retryFailed` in all built-in locale dictionaries) and gates QueueDock Steer, Cmd/Ctrl+Enter steering, and the primary Steer mode by `session.steeringAvailable !== false`. Steering capability does **not** gate Stop/cancel: `primaryStops` stays `running && !sending && (empty || blocked !== undefined)` and `interruptible` stays `running && sending`, so harnesses without steer capability still show Stop while running/sending. | Applies to pristine 0.3.0-rc.3 on its own. |
| `0003-aw-composer-placeholder.patch` | `src/apps/client/vendor/dsh/packages/dsh-client-ui-conversation/lib/client.js` | AW does not register slash-command or `@` file/session reference sources, so zh/en `placeholder.default` / `placeholder.hero` must not advertise `/` commands or `@` references; they name text plus the `+` image/file picker instead. | Must be applied **after 0002**: both patches edit the same single minified line (line 28) of the conversation bundle, so it cannot apply to pristine alone. |

## Apply

From the repository root (paths in the patches are repository-root relative):

```bash
git apply src/apps/client/vendor/dsh/patches/0001-chunk-url-direct-package.patch
git apply src/apps/client/vendor/dsh/patches/0002-queue-failed-and-steer-gating.patch
git apply src/apps/client/vendor/dsh/patches/0003-aw-composer-placeholder.patch
```

Or let the script do the same in filename order after mirroring:

```bash
node scripts/vendor-dsh.mjs --patches-only
```

`git apply --check <patch>` (from the repository root, against pristine files
or sequentially after the preceding patches) validates applicability. The
current working tree's `dsh-client-modules` and `dsh-client-ui-conversation`
bundles are exactly pristine 0.3.0-rc.3 + these patches in order.

[`../INTEGRITY.json`](../INTEGRITY.json) records the SHA-256 of every file in
the patched tree. `node scripts/check-vendor-integrity.mjs` (also run by
`make check` and the client build) fails if `packages/` or `web-shell/` differ
from it in any way; `make check-vendor-replay` re-mirrors the pinned npm
release into a temp directory, replays these patches and verifies the result
against the committed manifest. Regenerate the manifest with
`node scripts/vendor-dsh.mjs --integrity-only` when the patch sequence changes.

## Adding or changing a patch

- Any change under `../packages/` or `../web-shell/` must be delivered as a
  standard unified diff named `NNNN-<slug>.patch` here; inline edits are a
  violation (ADR-0018 / `THIRD_PARTY_NOTICES.md`) and are overwritten by the
  next mirror.
- Keep patches minimal and reversible, and never patch generated artifacts in
  place unless a patch is the documented delivery form.
- If an earlier patch changes, re-generate any later patch that depends on the
  same file/line and update this table and the patch headers. Verify the full
  sequence with `git apply --check` and `node scripts/vendor-dsh.mjs
  --patches-only`; failures must stop the process. Then commit the regenerated
  `../INTEGRITY.json` and confirm `node scripts/check-vendor-integrity.mjs`
  passes.
