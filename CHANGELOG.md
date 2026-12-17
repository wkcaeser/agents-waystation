# Changelog

## [0.1.1] - 2026-12-18

Agents Waystation 0.1.1 is a preview release speaking protocol v2. The web
client is served by the Server at the origin root; Windows/macOS desktop shells
bundle a Connector sidecar, while the Android shell has no sidecar and loads the
Server's web client.

### Added

- **Self-hosted control plane and clients.** The Go Server provides the REST
  API, the WTP v2 realtime protocol, accounts and pairing, session event
  mirroring and attachments (PostgreSQL is required; Redis is optional). The
  Connector runs on each working machine, scans the Codex, Claude Code, DSH and
  ACP native session stores and executes commands over an outbound WebSocket.
  The React web client is served same-origin by the Server; Windows/macOS
  desktop shells bundle the Connector sidecar; the Android shell is a
  viewer/controller without a sidecar.
- **One Harness per Native Store.** Claude Code, Codex and DSH session files
  remain the source of truth. CLI/app-server, ACP and DSH Web transports are
  bound drivers: the Harness advertises their capability union, routes commands
  to the native driver and falls back to ACP only for safe pre-delivery
  failures, and keeps active turns, interrupts and approvals on the owning
  driver. ACP agents without a native file-backed store remain standalone ACP
  Harnesses. Canonical session IDs and `session_aliases` resolve existing ACP
  Claude sessions to the canonical Claude session, including `/s/<id>` deep
  links.
- **Packaged clients default to the hosted instance.** Official Windows/macOS
  and Android packages open the Connect screen pre-filled with
  `https://aw.wkcaeser.top`; **Change server** points them at any other
  deployment, and fork builds can override the default with
  `WAYSTATION_DEFAULT_SERVER_URL`.
- **Android Google sign-in through a PKCE deep link.** The system browser
  performs the server-owned Google OAuth and returns through
  `waystation://oauth/callback`; the app exchanges the one-time code at
  `POST /api/v1/auth/app/token` and lands on `/auth/app/boot` with the normal
  session cookies. No Play services SDK or OAuth client registration is needed
  for this path.
- **Android downloads use the system save-as picker.** A download opens the
  system document picker (`ACTION_CREATE_DOCUMENT`), writes the response into
  the chosen location with the WebView session cookie, reports progress and
  cancellation, and offers to open the result.
- **Vendored DeepSeek Harness Web 0.3.0-rc.3 client.** The web client embeds DSH
  Web `0.3.0-rc.3`: 28 browser packages and the single Vite shell, copied to
  `dist/plugins/<id>/` with package-local chunks by the client build. The mirror
  is reproducible with `node scripts/vendor-dsh.mjs`, which verifies npm tarball
  hashes, writes `VERSIONS.json` and applies the recorded patches under
  `src/apps/client/vendor/dsh/patches/` in filename order. The first-screen gzip
  budget is 2 MB. `scripts/aw-boot-audit.mjs` serves a built client against a
  mock API and reports entry activation, boot errors, mounted slots and root UI
  rendering. The vendored tree's README and the root `THIRD_PARTY_NOTICES.md`
  document the mirror, patch policy and third-party compliance.
- **AW file preview and download panel.** Clicking a Markdown file link — DSH
  0.3 `fileMention`/`fileLink` buttons or `dsh-resource://file/...` resources —
  opens AW's own panel rather than the stock document-preview sidebar tab that
  AW omits. The panel reads text or images through the authenticated `/api/file`
  endpoint, resolves relative paths against the active session's working
  directory, positions at a requested line number, offers Download, and shrinks
  to the viewport on phones. Host file downloads remain streamed by `/api/file`
  through the Connector; Android hands them to its save-as picker.
- **External link routing.** The client intercepts external http(s) anchor
  clicks and `window.open` in `index.html`. In a web browser the link opens in a
  new tab/window; in the desktop and Android shells the client calls the Tauri
  opener plugin's `open_url` command; the remote capability's opener grant is
  `opener:allow-open-url`, scoped to `http://*` and `https://*`. This hands the
  link to the system default browser, so the WebView never navigates away.
  Same-origin links remain in the app.
- **Session and queue controls.** The AW model/Harness picker groups providers,
  supports search and radio choices, and uses a bottom-sheet layout on phones.
  Queue steering (composer mode, QueueDock Steer and the keyboard steer gesture)
  is gated by the session's harness capability, while Stop/cancel stays
  available for every running session. Failed queue rows display their failure
  reason and a Retry action.
- **Accounts, monitoring and push.** Email/password and Google sign-in, open or
  invite-only registration, an active-user cap, Host pairing, Web Push
  notifications, host resource/GPU/process/Docker monitoring, and per-session
  file lists.

### Changed

- **DSH 0.3 session contract support.** The client's `aw.services` layer adapts
  to DSH 0.3 history loading with deferred `consumeOlder`, retain facets and
  connection counts, pending-submission attachment structure, `remote.$stream`
  and `sessionStatus`, `toolResults`, session events and Cordis 4.2 session
  scope, while keeping AW's own session transport, model/Harness picker and
  branding slots. The composer placeholder names only the image/file picker
  instead of unsupported `/` or `@` commands.
- **Turns have no built-in wall-clock limit.** Claude Code, Codex, DSH and ACP
  turns run until they finish or an explicit Stop cancels them; approvals and
  questions stay open until answered, withdrawn or the turn ends. Server and
  Connector reconnects do not terminate a running agent process, whose result
  is delivered from the durable outbox.
- **Workspace grouping and titles.** Sessions are grouped by canonical working
  directory (including Windows extended-length paths), and every workspace title
  names its host and lists every host sharing a path.
- **DSH Web transport.** The Connector reads the DSH Web model catalog
  (`models/catalog`), keeps attachment-bearing creates on the DSH Web path and
  forwards image/file attachments, and uses explicit DSH turn boundaries for
  streaming and settlement.
- **Desktop shell behavior.** The Windows installer stops a running app and
  Connector before extracting; the tray icon restores the hidden window; the
  title-bar app menu is a native popup; **Change server** remembers the previous
  workspace and the Connect screen offers **返回工作台 / Back to workspace**.

### Fixed

- **DSH failed and continuation turns keep their boundaries.** DSH
  `turn/start` and `turn/end` become canonical turn boundaries, a failed turn
  (for example a provider `429 RATE_LIMIT`) keeps its error reason, and a
  synthetic/continuation turn with no human user message (such as a background
  subagent notification) starts its own turn instead of appending steps after
  the previous turn's `turn/end`.
- **DSH windows and ordinals self-heal.** The Server detects events arriving
  after a closed turn's `turn/end` and re-materializes the window from the
  native session. When rebuilding its DSH cache, the Connector keeps fresh item
  ordinals while carrying old revisions over unchanged items, so sessions resync
  with user prompts and turn boundaries intact.
- **Claude Code transcripts keep the final reply and order.** Multi-row
  assistant messages, pending reasoning, synthetic bookkeeping rows and native
  open-turn state are handled correctly, with the generated title preferred;
  failed CLI runs close their trailing turn, and the project workspace is pinned
  to the first transcript `cwd`.
- **History, windows and queue delivery.** "Load earlier" relays older native
  turns and carries the host history cursor into the next fetch, so scrolling up
  walks the native history once instead of repeatedly requesting the same page
  and jumping the reader back. Complete sessions omit a phantom button, damaged
  event windows rebuild from the native session, and a Connector resync keeps the
  retained window and recent user messages. Queued prompts preserve uploaded
  images/files through edit and steering, wait for the real open turn before
  dispatch, dispatch once with native deduplication, and keep their placeholder
  visible until the durable user message arrives.
- **DSH 0.3 conversation presentation and coverage.** The chat folds intermediate
  work details into the final reply, and failed queue rows stay retryable and
  removable at phone width. Load-earlier, giant-turn and phone-queue flows are
  covered by the `e2e/v2` suite against the DSH 0.3 client.
- **Android shell details.** The download bridge attaches to every WebView,
  downloads use absolute URLs and the real filename, and Google sign-in falls
  back across the available native and system-browser flows.

[0.1.1]: https://github.com/wkcaeser/agents-waystation/releases/tag/v0.1.1
