# Upgrading the embedded DSH Web client

[简体中文](DSH_WEB_UPGRADE_CHECKLIST.zh-CN.md)

Use this checklist for a DSH Web version bump, a re-mirror, or a change to
AW's integration with a stock component. Each ID below matches the
[current feature inventory](DSH_WEB_FEATURES.md). Treat an unchecked row as
unverified; CI and the boot audit cover only part of this list.

## Prepare the candidate

- [ ] Record the old and candidate DSH Web versions and AW commit. Preserve a
  known-good AW static build for comparison and rollback. Identify whether the
  Connector's separate DSH Web driver or the native shells are also changing.
- [ ] Read the upstream release/migration notes and compare the published
  browser manifests and types for boot, package/chunk loading, Cordis service
  scopes, slots, session retains, streams, transcript events, uploads and
  settings. Read the patched components and the selectors listed in the
  [inventory](DSH_WEB_FEATURES.md#intentional-gaps-and-upgrade-sensitive-seams).
- [ ] Follow the [vendor procedure](../src/apps/client/vendor/dsh/README.md#upgrade--re-mirror-procedure)
  in a clean branch/worktree. Run `node scripts/vendor-dsh.mjs --version <candidate>`
  to regenerate the mirror and apply the ordered patches. `--out <scratch-dir>`
  is available for inspection and still replays the patches. The first patch
  failure blocks adoption: re-author against pristine candidate output, replay
  dependent patches, then regenerate. If upstream removes the need for a patch,
  verify the equivalent behavior before deleting it. Do not edit the mirror or
  generated static output by hand.
- [ ] Review the regenerated [vendor manifest](../src/apps/client/vendor/dsh/VERSIONS.json)
  (graph closure, platform modules, npm integrity and shell hashes), all
  retained licenses and fonts, and the package/config/entry expectations in
  the [build](../src/apps/client/build.mjs). Update the mirror default, versioned
  documentation and [notices](../THIRD_PARTY_NOTICES.md) when adopting the
  candidate, and check `DSH_VENDOR_VERSION` and event types in the
  [browser mapper](../src/apps/client/src/dsh-mapping/types.ts).
- [ ] Reconcile every compatibility hook with its new upstream counterpart.
  Prefer a stock slot/service hook where one actually exists; otherwise keep
  the smallest reproducible patch or build overlay and test its exact target.
  A previously matching selector or slot name alone is not proof that its
  payload, scope, or behavior is unchanged.

## Build and smoke tests

From the repository root, using the repository's Node/pnpm toolchain:

```bash
pnpm install --frozen-lockfile
pnpm --filter @waystation/client check
pnpm --filter @waystation/client test
pnpm --filter @waystation/client-core test
pnpm --filter @waystation/client build
pnpm exec playwright install chromium
node scripts/aw-boot-audit.mjs --dist src/apps/client/dist --out /tmp/aw-dsh-audit-desktop --viewport 1440x900
node scripts/aw-boot-audit.mjs --dist src/apps/client/dist --out /tmp/aw-dsh-audit-phone --viewport 390x844
```

- [ ] Review the build report: `budgetOk: true`, `firstScreenGzip <= 2000000`,
  the vendor integrity check passed, and the expected graph entries (currently
  28 stock package rows plus AW
  services and the gateway shim). Verify the copied shell and fonts,
  `plugins/<id>/client.js?rev=…`, sibling chunks, and cache busting after a
  reload across the version change. Check that lazy chunks also load on demand.
- [ ] Review both [boot audit](../scripts/aw-boot-audit.mjs) reports and
  screenshots: nonempty rendered root, composer/session tree at the appropriate
  viewport, expected slots, all entries active, no fatal panel, unexpected
  boot errors, failed HTTP requests or browser page errors. The mock deliberately
  closes the WTP socket; `v2/connect` in that run tells you nothing about real
  authentication, connectivity, or streaming. The idle audit does not cover an
  active reasoning glyph, approval takeover, or queue failure.
- [ ] Run `make check` and the appropriate [Playwright integration stack](../e2e/README.md).
  Use a disposable database and agent profiles: `e2e-stack.sh reset` drops its
  test database. Run `make e2e` for an upgrade; use explicit spec paths for
  targeted rechecks. The browser suite and mock smoke do not replace checks on
  a real Host and in the Tauri shells.

## Feature-by-feature acceptance

The evidence column gives an existing test or a source anchor for a manual
check. A listed test is not a claim of coverage for everything in its row.
Exercise both `zh` and `en` and desktop/phone layouts wherever the feature
has locale or breakpoint behavior.

| Check | Pass condition | Evidence or probe |
| --- | --- | --- |
| [ ] V1 · Module URLs | Eager platform modules activate and a lazy code-fence grammar loads with a sibling package URL; no `/??` request, missing chunk, or fallback render after a warm reload. | Boot audit plus DevTools network on a highlighted code block. |
| [ ] V2 · Failed queue and steer gate | Failed rows expose readable failure, Retry and Remove on phones. Retry re-admits one item. A steer-capable running session exposes both composer and queue Steer paths; a non-steer one cannot use either path or the accelerated keyboard gesture, but still exposes Stop. | [Failed phone queue](../e2e/v2/phone-queue-failed.spec.ts), [steering](../e2e/v2/steer.spec.ts), [stop races](../e2e/v2/stop-races.spec.ts); check both harness capability states explicitly. |
| [ ] V3 · Placeholder | New and existing composer text points to `+`/attachments and advertises neither unsupported `/` commands nor `@` references. | Check both languages; [mobile composer](../e2e/v2/composer-mobile.spec.ts) for the picker. |
| [ ] V4 · Active reasoning branding | During slow active reasoning, the AW glyph occupies the former stock glyph seat with the elapsed timer and accessible status intact. At phone width there is no extra row/overflow; reduced-motion mode stays readable. Holding and idle/done/stopped states retain their stock transitions and do not show a duplicate or stuck glyph. Review/rebase the guarded overlay against candidate chat output before building. | [Running indicator spec](../e2e/v2/running-indicator.spec.ts) plus visual checks in both themes and during holding. |
| [ ] C1 · Bootstrap, auth, reconnect | Authenticated home connects before any thread opens. Unauthenticated deep links go through sign-in and return. Reload/reopen a resumed browser/WebView after access expiry; the shared socket recovers and reconciles sessions/read state without a duplicate channel or send. A revoked/invalid session stops reconnecting and redirects to login, a protocol mismatch is terminal, and a transient policy close still reconnects; a network/timeout/5xx/429 auth refresh keeps the session unverified (`auth_unverified`) and retries instead of logging out. Boot auth (15s), script loading (20s), auth HTTP probes/refresh (8s each), recovery verification (`ensureAuth` + `me`, one 8s deadline) and connect preparation (single 20s deadline) time out to a retry/credential state; failed initial connects retry 1s to 30s, a failed recovery reconnect or socket connect timeout closes/reconnects into transient backoff, one refresh POST per 401 cycle is cached for 1s, and concurrent connects during transient recovery return `reconnect_pending` unless retried (session creation passes `retryNow`). Only `aw.services` wakes sockets: a hidden initial tab seeds its hidden timestamp; short hides leave a healthy socket alone while a 60s+ hide, an offline `online` event, or bfcache `pageshow` wakes/replaces it. | [Account connection](../e2e/v2/account-status.spec.ts), [multi-device](../e2e/v2/multi-device.spec.ts), [regressions](../e2e/v2/regressions.spec.ts), [auth recovery](../src/apps/client/src/services/aw-v2-client.test.ts), [client refresh tests](../src/apps/client/src/services/aw-client.test.ts), [resume policy](../src/apps/client/src/aw-services/resume-policy.test.ts); check expiry/resume with a real session. |
| [ ] C2 · Session contract | Select a draft, send and get exactly one real row while retaining the transcript/selection. Stop in an active session scope. Switch sessions and verify retained consumers release history, then return and stream status, tools and read updates again. Session search returns metadata matches (not transcript matches), ignores archived sessions, and handles abort without poisoning the cache. | [New session](../e2e/v2/new-session.spec.ts), [stop races](../e2e/v2/stop-races.spec.ts), [older-window release](../e2e/v2/load-earlier-walk.spec.ts), [session unit tests](../src/apps/client/src/services/aw-v2-sessions.test.ts) and [HTTP search tests](../src/apps/client/src/services/aw-client.test.ts); check both zh/en. |
| [ ] C3 · Transcript and history | Streaming prompt/answer/reasoning and tool/error states render in order. Load earlier walks whole turns, preserves the viewport and doesn't show on a complete/empty transcript. Giant turns, reconnect, synthetic/continuation turns and final-reply folding keep the correct user prompt and boundaries; a streamed delta message is reparented to its durable settlement turn, split `part0` is adopted only while the provisional stream id is unsettled, `part1` gets its own part, and emptied implicit scaffolding turns are dropped. Retained earlier history stops at the 50,000-event default and coalesced streaming stays smooth. | [Mapper tests](../src/apps/client/src/dsh-mapping/events.test.ts), [fold tests](../src/packages/client-core/src/v2/fold.test.ts), [long history](../e2e/v2/long-history.spec.ts), [giant turn](../e2e/v2/long-giant-turn-load-earlier.spec.ts), [DSH write](../e2e/v2/dsh-write.spec.ts); exercise real synthetic/failed DSH turns if the driver changed. |
| [ ] C4 · Composer, queue, assets | `+`, drag and paste reach the supported attachment surfaces; mobile selects multiple files where supported. Send text, image and file on a capable harness; check rejection on an incapable one. Test immediate prompt feedback, queued edit with retained attachments, queue dispatch/steer, stop, and historical images with no failed asset requests. Token stats remain visible without the misleading activity pill. | [Mobile composer](../e2e/v2/composer-mobile.spec.ts), [latency](../e2e/v2/latency.spec.ts), [queue send](../e2e/v2/queue-send.spec.ts), [images](../e2e/v2/image.spec.ts); verify drag/paste and real harness limits manually. |
| [ ] C5 · Approvals and questions | Allow/Reject and Stop use the notice's session and revision, including create-time approval. At phone width buttons remain reachable. For a real DSH question, submit an answer and verify the turn proceeds, the sheet closes after resolve/withdraw, and a reissued notice with a newer revision remains answerable. | [Flow](../e2e/v2/flow.spec.ts), [DSH write](../e2e/v2/dsh-write.spec.ts), [approval](../src/apps/client/src/services/aw-approvals.test.ts) and [question](../src/apps/client/src/services/aw-questions.test.ts) tests; real DSH question probe. |
| [ ] C6 · Settings and locale | Busy Enter `queue`/`steer` survives reload and respects capability; chat view, collapse, folded replies, usage and link settings round-trip. Change account locale and verify stock and AW copy agree after reload. | [Settings](../e2e/v2/settings.spec.ts), [locale tests](../src/apps/client/src/i18n.test.ts); inspect both AW and stock screens. |
| [ ] C7 · Workspace and links | Same canonical cwd on two Hosts groups correctly and shows provenance. Switch Host filter, pin/unpin, rename/archive/unarchive a session; unsupported workspace registry edits remain out of the menu. Open canonical and aliased `/s/<id>` routes; selecting a session updates the URL, back/forward reopens it, and a legacy alias is rewritten to the canonical id. A pending deep link is superseded only by a real gesture on a session/workspace control inside the sidebar container, a restored stock selection or composer interaction does not cancel it, a user-started draft clears `/s/<id>`, and clearing the selection writes no session URL. | [Grouping tests](../src/apps/client/src/workspace-groups.test.ts) and [routing tests](../src/apps/client/src/aw-services/routing.test.ts); check stock sidebar actions and deep links in the browser. |
| [ ] U1 · Static and slot branding | AW sidebar mark/name, empty hero mark, page title, and favicon render. None is accidentally replaced by stock branding when slots resolve late; slot registration uses the bounded stock lifecycle, reports a late registration failure separately from a missing-slot timeout, and leaves no retry timers or boot errors after teardown. | Both boot screenshots, a fresh-session view, and the [slot lifecycle tests](../src/apps/client/src/aw-services/slot-lifecycle.test.ts). Active reasoning is V4. |
| [ ] U2 · Harness/model picker | New and existing sessions use the right Host catalog, including refreshed options, provider grouping, search, supported reasoning/permission choices, and manual model fallback. Phone picker stays in-sheet with Back; new-session preference and cross-device selection land on the intended session. | [Picker](../e2e/v2/selection-picker.spec.ts), [new session](../e2e/v2/new-session.spec.ts), [state events](../e2e/v2/state-events.spec.ts), [model unit tests](../src/apps/client/src/model-picker.test.ts); compare real Codex and DSH catalogs. |
| [ ] U3 · Sidebar, Hosts, account | Row attribution/unread, Host pairing/management, monitor detail/file tabs, account sign-out, connected badge and verification banner/menu work. The account settings dialog exposes the push enable/disable control with the correct unsupported/denied/server-disabled/enabled/disabled/error state, and a subscription/notification click works on a supported origin. Dialogs trap focus, close on Escape and restore focus; keyboard activation reaches file paths and Host rows. | [Pairing](../e2e/v2/hosts-pairing.spec.ts), [monitor](../e2e/v2/host-monitor.spec.ts), [account status](../e2e/v2/account-status.spec.ts), [verification unit tests](../src/apps/client/src/services/aw-verification.test.ts), [notification unit tests](../src/apps/client/src/services/aw-notifications.test.ts), [push settings tests](../src/apps/client/src/aw-services/push-settings.test.ts) and [accessibility tests](../src/apps/client/src/aw-services/accessibility.test.ts). |
| [ ] U4 · Files and external links | Markdown file buttons and `dsh-resource://file/...` open the AW panel with session cwd and line respected; test text/image/binary, denial outside allowed roots, authenticated download from Host Details Files and from presented-file cards, and phone panel layout. External links open in a new tab or OS browser; same-origin links stay in the app; Android save-as writes the file. | [File API](../e2e/v2/files.spec.ts) and [Host monitor](../e2e/v2/host-monitor.spec.ts) tests, plus browser and actual Tauri WebView checks for preview/open/save. |
| [ ] U5 · Shells and unsupported surfaces | Open the same candidate from desktop and Android, sign in (including the platform OAuth path when configured), switch servers and return to the app. No new stock control should advertise an unsupported DSH action. A disallowed committed top-level page is replaced by the local Connect page (a wry redirect such as POST 307/308 can briefly begin/commit first); Android's early OAuth callback survives a cold start/resume for 10 minutes, matches only `http://tauri.localhost/connect.html` (port 80) or `tauri://localhost/connect.html`, keeps up to 8 consumed SHA-256 fingerprints for 24 hours, uses a handoff token with a 2-second watchdog/1.5-second probe fallback, and clears only on confirmed `ok`/`reload`; every OAuth callback (valid, invalid or cancelled) supersedes a previous callback/exchange and pending navigation, register/Google/login async chains re-check navigation after every await, native Google sign-in is single-flight across `remember_server`/`sign_in`/token exchange with fallback only for the current attempt, auto-resume falls back after 12 seconds and deliberate interaction cancels it; desktop Connector attempts are serialized (monitor skips contention, manual retry gets already-in-progress); exit-time server persistence requires a configured server URL and rejects login/API/auth/asset/sw/local pages; Android patch markers `AW_SAFE_AREA`/`AW_DOWNLOAD_BRIDGE` report missing anchors. | [Desktop](desktop.md), [Android](android.md), and the inventory's [intentional gaps](DSH_WEB_FEATURES.md#intentional-gaps-and-upgrade-sensitive-seams); use a packaged preview or staging shell for native handoffs. |

## Finish and record the result

- [ ] C4 session access: with a Connector-owned active run and an externally
  occupied session, check the composer dock on phone and desktop. Verify an
  active Connector-owned run shows just the normal Stop, including on reload,
  and the footer rechecks when it ends. Verify built-in Codex, Claude Code,
  DSH and ACP share the check and the fallback Stop binds to the exact active
  run when safe. Verify that a driver which cannot
  verify external activity reports a probable native open turn or unknown
  instead of available, and that DSH Web uses its native read-only wait/status
  API for available/occupied while stopping remotely only a tracked run.
  Verify there is no generic cross-client unlock and that only a verified
  dedicated Linux Codex writer offers confirmed takeover. Verify retry
  guidance is absent with an empty queue, then manually retry a failed item
  after release and verify it runs once.
- [ ] If the Connector's DSH integration changed, separately run its DSH
  bridge/runtime/event tests and exercise an isolated real DSH Host: create,
  catalog, stream, attachments, approval/question, interrupt/steer and native
  history/backfill. Use the [development guide](development.md) and
  [integration guide](../e2e/README.md). A browser-only DSH bump does not change
  which DSH version is installed on hosts.
- [ ] Capture the candidate version, build/budget result, audit reports,
  E2E/spec results and device checks. Explicitly record missing test coverage,
  manual checks still owed, and the static rollback artifact. A missing
  required check or a lost documented feature must be resolved before release.
- [ ] Update the [feature inventory](DSH_WEB_FEATURES.md), this checklist,
  vendor metadata/docs and [changelog](CHANGELOG.md). If a feature or a seam is
  intentionally retired, describe the replacement or user-visible difference
  and adjust the checks together.
