# Vendor patches

Two patches are applied to the vendored DSH 0.2.2-rc.1 client:

- `0001-queue-failed-and-steer-gating.patch` — QueueDock failed rows/Retry and
  session-capability steering (Spec-0038 §12.3/§12.4). Apply from the repo root
  with `git apply src/apps/client/vendor/dsh/patches/0001-queue-failed-and-steer-gating.patch`.
- `0002-aw-composer-placeholder.patch` — the stock composer hint claims `/`
  commands and `@` file/session references; the fused Waystation client supplies
  neither, so the hint names only text plus the `+` attachment picker. Apply
  from the repo root with
  `git apply src/apps/client/vendor/dsh/patches/0002-aw-composer-placeholder.patch`.

No other patches are applied.

The W2 scaffold consumes `web-shell/` and `packages/*` exactly as mirrored by W1
(hashes in `../VERSIONS.json`) and adds no inline edits. Branding and boot
behavior live outside vendor code:

- the browser tab title is rewritten by a `MutationObserver` in
  `src/apps/client/index.html`;
- the host-fed services are replaced by the `aw.services` graph entry in
  `src/apps/client/src/aw-services.client.ts`.

Any future change under `../packages/` or `../web-shell/` must land here as
`NNNN-<slug>.patch` with a "why" header (ADR-0018 compliance), then be replayed
by the upgrade procedure in `../README.md`.
