# Embedded DeepSeek Harness Web: current feature inventory

[简体中文](DSH_WEB_FEATURES.zh-CN.md)

Agents Waystation (AW) uses the DeepSeek Harness (DSH) Web renderer for its own
sessions. The browser neither connects to a DSH Host directly nor uses a
machine's installed DSH to render the app. The [vendor manifest](../src/apps/client/vendor/dsh/VERSIONS.json)
pins the current client baseline to **DSH Web `0.3.0-rc.3`** (28 browser
packages and one prebuilt Web shell). The Connector's optional DSH Web driver
is a separate integration for running sessions on a Host; changing the
vendored browser client does not upgrade that driver or the Host's DSH install.

This is a living source inventory. Update the relevant row and the
[upgrade checklist](DSH_WEB_UPGRADE_CHECKLIST.md) whenever a dependency, slot,
overlay, supported feature, or test changes. Record shipped changes in the
[changelog](CHANGELOG.md). The [product architecture](architecture.md) covers
deployment and the rest of the protocol.

## How it fits together

```mermaid
flowchart LR
    subgraph Build[Build time]
      NPM[Published DSH browser packages and Web shell] --> Mirror[Integrity-checked mirror and ordered patches]
      Mirror --> BuildAW[AW client build and chat glyph overlay]
      AWSrc[AW HTML, gateway shim, and services] --> BuildAW
      BuildAW --> Dist[Static shell, plugin rows, and boot graph]
    end
    subgraph Client[Browser or AW Tauri WebView]
      Shell[DSH Web shell and package loader] --> UI[DSH conversation, sidebar, and settings]
      Shell --> AW[AW service faces, slot content, and browser adapters]
      UI <-->|"slots, stores, scoped services"| AW
    end
    subgraph Backend[Waystation backend and connected hosts]
      Server[AW Server] <--> PG[(PostgreSQL)]
      Server <-->|"Connector protocol"| Connector[AW Connector]
      Connector <--> Agent[Host harness and native session store]
    end
    Dist --> Shell
    AW <-->|"REST and one WTP v2 socket"| Server
```

The [mirror script](../scripts/vendor-dsh.mjs) verifies tarball integrity,
records package and shell provenance, replays the [ordered vendor patches](../src/apps/client/vendor/dsh/patches/README.md),
and writes the final-tree SHA-256 manifest `vendor/dsh/INTEGRITY.json`.
The [build](../src/apps/client/build.mjs) checks the graph against that manifest,
verifies every vendored file against `INTEGRITY.json` offline before building,
copies the shell and package entry/chunk files, bundles the two AW modules,
and generates relative, revisioned plugin entries and loading batches in
`window.__DSH_BOOT__`. The Server serves the resulting static client from
its own origin. The browser does not fetch npm packages or need a Node process.
The build reports a first-screen gzip budget of 2,000,000 bytes for HTML, shell,
and eager plugins; a production build exits non-zero above that budget unless
`--allow-budget-overrun` is passed. Shell fonts and lazy grammar chunks are
excluded from that metric, but still ship.

### DSH package boundaries

| Layer | Implementation and AW boundary |
| --- | --- |
| Module and UI platform | The prebuilt shell provides its platform modules, including Cordis and the store. Stock module-loader, React/DOM/Virtual, slots, primitives, dockkit, renderer, theme, and locale packages provide the UI platform. AW supplies graph/config data and a compatibility bootstrap in the [HTML entry](../src/apps/client/index.html). |
| Navigation and presentation | Stock layout, responsive, context-menu, sidebar, right-sidebar, workspace, session, session-status, shortcuts, and resources packages handle frame and interaction. AW provides the workspace/session data and adds branded/sidebar content. Stock `contextMenus` and `configForms` remain stock-owned. |
| Conversation | Stock conversation, chat, trajectory, approval, tool, attachment, file-upload, file-drag, input-trigger, and settings packages render and arrange the controls. AW supplies remote data, policies, overlays, and custom picker/notice interfaces. Presence in the graph does not imply that all upstream capabilities work. |
| Gateway replacement | The [AW shim](../src/apps/client/src/aw-dsh-gateway-shim.client.ts) provides `RemoteSnapshotStream` under `@deepseek-ai/dsh-api-gateway` for module compatibility and has a no-op `apply`; the real gateway would install a competing `remote`. [AW services](../src/apps/client/src/aw-services.client.ts) provides the actual `sessions`, `workspaces`, `remote`, its directory-picker/settings/session/tool-results/session-status faces, `connection`, and `remoteAccess`. |

### Direct changes to upstream client behavior

| ID | Mechanism | What changes and why |
| --- | --- | --- |
| V1 | Vendor patch [`0001`](../src/apps/client/vendor/dsh/patches/0001-chunk-url-direct-package.patch) in the module loader | Resolves package-local chunks as sibling files of each package's direct `client.js` URL; AW has no upstream `/??` combo route. This affects eager dependencies (including React) and lazy files (such as syntax-highlight grammars). |
| V2 | Vendor patch [`0002`](../src/apps/client/vendor/dsh/patches/0002-queue-failed-and-steer-gating.patch) in conversation | Presents failed QueueDock items with failure text and Retry. Gates Steer controls and the accelerated submit path on the session's `steeringAvailable`; Stop/cancel remains controlled by running/sending state so a non-steer harness can still be stopped. |
| V3 | Vendor patch [`0003`](../src/apps/client/vendor/dsh/patches/0003-aw-composer-placeholder.patch) in conversation | Changes Chinese and English placeholder copy to point to the `+` image/file attachment picker without implying support for `/` commands or `@` references. Authored on top of V2. |
| V4 | Build overlay in [`running-indicator.mjs`](../src/apps/client/running-indicator.mjs) for the chat package | The stock `RunningStatus` renders its private `RunningWhaleTail` directly; the sidebar and hero brand slots cannot reach it. The build checks the upstream marker and replaces only the decorative active-reasoning child with a static AW mark (`aria-hidden`). The emitted bundle's revision hashes the result. The timer, live region, layout and holding path stay stock; the mirror is unchanged. |

### AW service contracts and transcript data

| ID | Surface | What AW supplies |
| --- | --- | --- |
| C1 | Boot and connectivity | The [HTML entry](../src/apps/client/index.html) supplies WebView compatibility shims, boot diagnostics/fatal fallback, an auth check before loading the stock UI, and recovery from a stale chunk load; boot auth has a 15-second timeout and script loads 20 seconds. [AW services](../src/apps/client/src/aw-services.client.ts) opens one shared realtime connection at sign-in (before a session opens) and exclusively owns socket wake on visibility/online/pageshow while [AW v2 sessions](../src/apps/client/src/services/aw-v2-sessions.ts) only refreshes the REST catalog. [AW HTTP](../src/apps/client/src/services/aw-client.ts) and [realtime](../src/apps/client/src/services/aw-v2-client.ts) clients handle tri-state cookie refresh/requests and connection setup: auth HTTP probes/refresh are 8 seconds each, recovery verification (`ensureAuth` + `me`) has one 8-second deadline, connect preparation has one 20-second deadline, failed initial connects retry from 1 to 30 seconds, and a failed recovery reconnect or socket connect timeout closes the stale socket and arms transient backoff. One refresh POST per 401 cycle is reused for 1 second, and a concurrent connect during transient recovery returns retryable `reconnect_pending` unless called with `retryNow` (user-initiated session creation does). Only a confirmed auth rejection is terminal: network, timeout, 5xx and 429 refresh failures stay unverified (`auth_unverified`) and retry, terminal unauthorized redirects to login, protocol mismatch is terminal, and transient 1008 closes still reconnect. A hidden initial tab seeds its hidden timestamp; short visibility hides leave a healthy socket alone, hiding at least 60 seconds or an offline `online` event wakes/replaces it, and bfcache `pageshow` restores force a wake. |
| C2 | Session contracts | [AW v2 sessions](../src/apps/client/src/services/aw-v2-sessions.ts) handles session list and faces, draft-to-real materialization, selection, submission lifecycle, stop, retention and session search (`AwV2Sessions.search`, backed by the REST search endpoint with abort handling and a short page cache). Retain facets track consumers and release inactive windows. The [AW service adapter](../src/apps/client/src/aw-services.client.ts) creates a Cordis-compatible per-session scope for stock conversation services and approvals and adapts `remote.$stream`, session events/status/read state and `toolResults.watch`. |
| C3 | Transcript and history | [Client core](../src/packages/client-core/src/v2/sync.ts) syncs bounded canonical event windows over WTP v2; its [fold](../src/packages/client-core/src/v2/fold.ts) produces a view model, reparenting a streamed delta message to its durable settlement turn, adopting split `part0` only while the provisional stream id is unsettled, giving `part1` its own part, and dropping emptied implicit scaffolding turns. The [DSH mapper](../src/apps/client/src/dsh-mapping/events.ts) translates it for stock turn/step, prompt, assistant text/reasoning, tool and attachment renderers. AW v2 sessions implements older-page loading, deferred `consumeOlder`, and viewport anchoring; earlier history is capped at 50,000 retained events by default (`UNLIMITED_EARLIER_EVENTS` opts out). The streaming path caches folded view models, coalesces transient deltas to 33 ms and uses per-entry content signatures. Final-reply folding keeps intermediate progress in work details with the default chat settings. |
| C4 | Composer, queue, and attachments | The stock composer submits through AW session faces; draft and pending submission state lets the composer show an admitted send before the corresponding event lands. Queue editing, removal, retry, and steering go through AW queue actions. Built-in Codex, Claude Code, DSH and ACP share a [session access check](../src/apps/client/src/aw-services/session-access.ts). It refreshes on run transitions, Codex writer conflicts, and reconnect. When it verifies that the running task belongs to the Connector, the normal composer Stop is the only stop control. Otherwise the footer reports access separately and requires a token for any confirmed stop or takeover. Drivers that cannot verify external activity report a probable native open turn or unknown, never available; DSH Web uses its native read-only wait/status API for available/occupied when it owns the session and can stop remotely only a tracked run. External takeover is limited to a verified dedicated Linux Codex writer. Retry guidance requires an actual failed queue item; checks and stops never replay it. AW intercepts the stock `+` affordance to open the multi-file input used by attachment surfaces. The inline upload bridge and `remote` upload face adapt the stock upload contract to AW's asset API; submitted and historical assets are mapped for display and the selected harness's capability determines what can be sent. Composer CSS trims the picker to the available width and hides the misleading whole-session activity counter derived from a partial window (token usage remains). See the [queue guide](queue.md), [HTML entry](../src/apps/client/index.html), and [AW services](../src/apps/client/src/aw-services.client.ts). |
| C5 | Approvals and questions | AW opens stock approval cards in the correct session scope, maps outcome to the adapter option and notice revision, and supplies a Stop button and narrow-width card styles. A supported, answerable DSH question is rendered in AW's question sheet and sent as a revisioned answer payload; it is not routed to the stock yes/no card. An unparseable question stays with the waiting-input reminder. See the [approval](../src/apps/client/src/services/aw-approvals.ts) and [question](../src/apps/client/src/services/aw-questions.ts) adapters. |
| C6 | Settings and language | The stock settings UI edits AW-backed `ui-conversation` busy-Enter and `ui-chat` transcript/collapse/usage/link preferences stored in the browser. `queue` is the default busy-Enter mode; `final` is the default folded-reply setting. Account language (`zh`/`en`) syncs AW and stock locale with the account preference and reloads after change. See [AW services](../src/apps/client/src/aw-services.client.ts) and [locale helpers](../src/apps/client/src/i18n.ts). |
| C7 | Workspace navigation and session identity | AW projects sessions into workspaces grouped by canonical working directory across Hosts; host filters and row badges expose provenance, and pins are page-local. Supported session actions remain accessible while unsupported workspace registry edits are gated off. The active session synchronizes with `/s/<id>` through `pushState`/`replaceState`/`popstate`; a legacy alias is resolved to the canonical session and the URL is rewritten with `replaceState`. A pending deep link is superseded only by a real user gesture on a session/workspace control inside the sidebar container within a 2-second intent window; a user-started draft cancels the open route and clears `/s/<id>`, and a cleared selection is handled without writing a session URL. See [AW services](../src/apps/client/src/aw-services.client.ts), [routing](../src/apps/client/src/aw-services/route-sync.ts) and [workspace grouping](../src/apps/client/src/workspace-groups.ts). |

### AW-owned screens, slots, and browser hooks

AW registers its slot content through the stock `slots.inject` lifecycle when
available, falling back to a bounded short retry, with a 15-second watchdog and
a teardown disposer; a late slot-registration failure is reported separately
from a missing-slot timeout, and it does not leave long-running retry timers
behind when a slot never appears.

| ID | Surface | Entry points and behavior |
| --- | --- | --- |
| U1 | Product identity | `sidebar.brand.mark`, `sidebar.brand.name`, and `conversation.hero.brand.mark` receive AW branding from [AW services](../src/apps/client/src/aw-services.client.ts); the [HTML entry](../src/apps/client/index.html) keeps the product title and the build adds the favicon. Active reasoning uses V4 instead of these slots. |
| U2 | Harness and model selection | `conversation.input.left` hosts the AW picker, and `conversation.composer.dock` shows the existing session's harness. New drafts select a Host/harness and use its per-target remembered preferences. Existing sessions select supported model/effort/permission fields. Searchable model results are grouped by provider; narrow screens use an in-sheet option picker. Text fields keep manual input where the catalog advertises it. AW refreshes the Host catalog rather than requiring the upstream model-selection package. See [selection UI](../src/apps/client/src/aw-services.client.ts), [model picker helpers](../src/apps/client/src/model-picker.ts), and the Connector's [catalog implementation](../src/services/connector/internal/catalog.go). |
| U3 | Sidebar, Hosts, and account | `sidebar.session.row.trailing` shows AW harness/Host/unread badges. The AW Hosts panel is mounted into the sidebar and offers pairing, filtering, Host management and metric details (including advertised accelerator/process/Docker views), plus a Host-scoped file entry point. `sidebar.footer.action` hosts account actions and the realtime badge; `shell.bottom` hosts the email verification reminder (also reachable from account/Hosts flows). Browser push uses [AW notifications](../src/apps/client/src/services/aw-notifications.ts) and the [service worker](../src/apps/client/sw.js); the account settings dialog hosts the push enable/disable control and reports unsupported, denied, server-disabled, enabled, disabled and error states. Dialogs trap focus, close on Escape and restore focus; file paths and Host rows are keyboard operable. See [AW services](../src/apps/client/src/aw-services.client.ts), [push settings](../src/apps/client/src/aw-services/push-settings.ts) and [Host monitoring](monitoring.md). |
| U4 | Preview, download, and external links | AW wraps `sidebarRight.openResource`/`openResourceIn` for `dsh-resource://file/...` and handles stock Markdown file button/link DOM. AW's panel reads authenticated `/api/file`, resolves session-relative paths, previews text/images, scrolls text to a requested line, and offers Download. Host Details has a Files tab for downloading an absolute path within configured workspace roots, and the HTML intercepts presented-file downloads. External HTTP(S) links go to a new browser tab/window or the system browser through the Tauri opener; same-origin navigation stays in the app. Android downloads go through the platform save-as flow. See [AW services](../src/apps/client/src/aw-services.client.ts), [HTML hooks](../src/apps/client/index.html), and [Host files](files.md). |
| U5 | Native shells | The [Connect screen](../src/apps/client/connect.html), [desktop shell chrome](../src/apps/client/shell.html), and [local settings page](../src/apps/client/settings.html) are AW assets generated alongside the web app. Windows/macOS can run a bundled Connector sidecar; Android has no sidecar and loads the same Server URL. The [native app](../src/apps/shell-desktop/src-tauri/src/lib.rs) and [remote capability](../src/apps/shell-desktop/src-tauri/capabilities/remote.json) implement the approved WebView handoffs. Top-level navigation is guarded and committed disallowed pages are replaced with the local Connect page, though a platform redirect (for example POST 307/308) can begin or briefly commit before replacement. Android persists an early OAuth callback in app-private `SharedPreferences` (10-minute pending TTL, synchronous `commit()`, cleared launch-Intent data, bounded set of up to 8 consumed SHA-256 fingerprints for 24 hours), delivers it with a per-handoff token, independent 2-second watchdog and 1.5-second probe fallback only after the loaded exact `http://tauri.localhost/connect.html` (port 80) or `tauri://localhost/connect.html` is ready, and clears the pending receipt only after `ok`/`reload`. Every OAuth callback (valid, invalid or cancelled) supersedes a previous callback/exchange and pending navigation; register/Google/login async chains re-check the navigation sequence after every await, native Google sign-in is single-flight across `remember_server`, `sign_in` and token exchange, and the browser fallback runs only for the current attempt; automatic resume falls back after 12 seconds and deliberate credential-card interaction cancels it. Desktop Connector start attempts are serialized across monitor, start and manual reconnect (monitor skips contention; manual retry gets an already-in-progress error). Exit-time server persistence requires a configured server URL and rejects login/register/portal/API/auth/asset/sw/local pages. Android patch markers `AW_SAFE_AREA` and `AW_DOWNLOAD_BRIDGE` report errors when expected anchors are missing. See [Desktop](desktop.md) and [Android](android.md) for server switching, OAuth, tray, and platform caveats. |

### Intentional gaps and upgrade-sensitive seams

- The full upstream API gateway, upstream model-selection plugin, command palette
  capabilities supplied by `ui-commands`, skill and deliverables UI packages,
  schedules, terminals, and the stock document-preview tab are outside this
  graph. A vendored input-trigger/attachment package does not enable AW slash
  commands or `@` references. The AW directory-picker face reports unavailable;
  it is distinct from AW's working-directory value and file preview. Some
  stock compatibility RPCs similarly return unavailable, idle, or empty
  results (see `createRemote` and the v2 session contract).
- The session-files API and session/turn Files action helpers still exist, but
  the latter are not registered by the current browser plugin. The Host
  Details Files tab, presented-file downloads and Markdown preview are the
  current UI paths; the API alone does not make a session Files panel visible.
- Slots and synthetic service scopes are explicit dependencies. DOM hooks
  for composer layout, attachments, approval layout/Stop, Host placement,
  and file links/downloads depend on stock selectors or labels. A successful
  boot can still leave those features broken after a DSH upgrade.
- The Connector's [DSH bridge router](../src/services/connector/internal/dsh_bridge_router.go)
  and [DSH Web events adapter](../src/services/connector/internal/dsh_web_events.go)
  are separate from the browser mapper. A browser boot or mock-harness smoke
  cannot verify real DSH transport, approvals/questions, catalog, or native
  history behavior. Use the [checklist](DSH_WEB_UPGRADE_CHECKLIST.md) to run the
  checks appropriate to the integration being changed.
