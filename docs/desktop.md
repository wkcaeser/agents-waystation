# Desktop app

The desktop app is a Tauri 2 shell for Windows and macOS. It is a viewer and
controller for a Waystation server: it does not run an agent in the cloud and it
does not reimplement the web UI. It opens the same web client the server serves,
and it bundles a Go Connector so the machine it runs on can host agent sessions.

The current preview is **Agents Waystation 0.1.2** (protocol v2; the release
version is in [`version.json`](../version.json)). Download the Windows x64
installer
[`waystation-0.1.2-x64-windows-setup.exe`](https://github.com/wkcaeser/agents-waystation/releases/download/v0.1.2/waystation-0.1.2-x64-windows-setup.exe)
from the [v0.1.2 release](https://github.com/wkcaeser/agents-waystation/releases/tag/v0.1.2).
The macOS arm64 `.app`/`.dmg` is built by the manual `desktop-mobile.yml`
workflow and is not part of the published 0.1.2 release. Installers are
unsigned; Windows SmartScreen and macOS Gatekeeper warn about an unknown
publisher. Official builds default to the hosted instance
(`https://aw.wkcaeser.top`) and can be pointed at any self-hosted server on the
Connect screen.

![Connect screen](images/connect-desktop.png)

## How it starts

The app product name is **Agents Waystation** and its bundle identifier is
`com.wkcaeser.waystation`. The preview is version `0.1.2` from
[`version.json`](../version.json).

1. The frameless main window loads the bundled `shell.html`: title bar, window
   controls and the **应用** menu, which opens a native popup with **设置…**,
   **更改服务器…**, **隐藏到托盘** and **退出**. Closing the window hides the
   app to the tray; clicking the tray icon (or **打开主界面** in its menu)
   restores and focuses the window, and **退出** really exits it.
2. The shell remembers the last server in the desktop settings file and opens it
   directly in a content webview below the title bar. A fresh install shows the
   bundled `connect.html` screen (pictured above). Official builds pre-fill the
   hosted instance (`https://aw.wkcaeser.top`); **更改服务器…** returns to the
   Connect screen to point the app at your own deployment.
3. After login, the content webview stays on the server's web client. The
   Windows installer stops the running app and Connector before extracting, so
   an upgrade does not fail on locked executables.

Desktop remembers the server origin in its local settings (and the Connect page
keeps it in local storage). Every resume goes through the server's `/login`
route rather than a local "signed in" flag, so password, Google and one-time-code
sign-ins are treated the same way: a still-valid session opens the workspace
directly, and an expired one sends the WebView back to the Connect screen
(`?resume=failed`) instead of showing the server's login form inside the app.
  **应用 → 更改服务器…** returns to the Connect screen at any time and remembers
the workspace you came from; the screen offers **返回工作台** to return with the
existing session. The shared Connect screen accepts `http://` only for loopback
hosts `localhost` and `127.0.0.1`, such as `http://127.0.0.1:8080` (not `::1` or
other loopback aliases); LAN and public servers must use HTTPS (bare LAN
hostnames default to `https://`). A legacy remembered plain-HTTP LAN server is
rejected by the shell and returns to the Connect screen.
The Connect screen's automatic resume falls back to the credential form after
12 seconds if navigation does not complete (for example when a native IPC step
stalls); deliberate interaction with the credentials card cancels a pending
auto-resume. Every OAuth callback, including an invalid or cancelled one,
supersedes a previous callback/exchange and pending navigation; register,
Google and login async chains re-check the navigation sequence after every
await.

![Session view](images/web-session.png)

## Bundled Connector

Desktop builds include the Go Connector as a Tauri sidecar. `scripts/build-sidecar.sh`
compiles it into `src/apps/shell-desktop/src-tauri/binaries/waystation-connector-<target-triple>`,
which is what the `externalBin` entry in `tauri.conf.json` expects.

- The shell starts the sidecar after login with `--server <origin>` and
  `--host-kind desktop`. When this machine is not paired yet it mints a pairing
  code through the logged-in server session and passes it as `--pair-code`; the
  Connector then persists its token in `~/.waystation/connector`.
- Automatic start requires the content WebView to sit on the configured
  server's origin. A stored token is reused only when the shell-owned pairing
  record `connector-pairing.json` (mode `0600` on Unix-like hosts, in the
  per-user app config directory) names the same server and the token's recorded
  state server matches that origin; a fresh machine with no token or record may pair
  automatically on that origin. A token with no record, or a record for a
  different server, blocks auto-start and shows the pairing as needing repair.
  Changing the server stops the Connector and requires an explicit
  reconnect/re-pair, so a token from one server is never presented to another.
  The Connector itself also refuses an origin-less or mismatched token when its
  server is configured explicitly. The monitor retries failed starts with capped
  exponential backoff (12 seconds up to 120 seconds), checks that the sidecar is
  available before minting a pairing code, and bounds its pairing-code request
  at 15 seconds total / 10 seconds connect. Monitor retries, automatic start
  and manual **重新连接/重连** share one serialized attempt guard, so they cannot
  mint duplicate pairing codes or spawn two sidecars; the monitor skips
  contention and a manual retry while another attempt is in progress returns an
  already-in-progress error.
- The Connector runs only while the app process is alive and the content view
  is on a logged-in workspace. Signing out stops it; hiding the window to the
  tray keeps it running.
- **设置…** (应用 menu, tray menu or `Ctrl+,`) opens the local `settings.html`
  window. Its Connector pane shows the current status and the harnesses detected
  on this machine, offers **重连**, and reflects the automatic start/stop
  lifecycle (start after login, stop on sign-out or quit). The same window
  exposes the local launch preferences (start at login and silent start,
  implemented on Windows) and account sign-out. Settings are stored in the
  Tauri app config directory and never synced to the server.
- There is no Windows service and no separate Connector install. On Windows the
  app's own start-at-login toggle writes the per-user
  `HKCU\Software\Microsoft\Windows\CurrentVersion\Run` value `Agents Waystation`
  (with `--silent` when silent start is enabled); it is written only when the
  user enables it. A native Windows service wrapper is not implemented.

The Connector sidecar is a desktop-only component. The Android build has no
sidecar and never scans local agent files; see [Android app](android.md).

The main content webview loads the web client from the server, so server and
web-client updates need no desktop reinstall; restart or refresh the app. The
bundled Connector is part of the installer: install a new desktop package only
when the Connector sidecar or the native shell changes.

## Files and links

File links in the server-served client — Markdown file mentions/links and
`dsh-resource://file/...` resources — open AW's authenticated `/api/file`
preview panel instead of the missing stock DSH document-preview tab. The panel
previews text and images, resolves relative paths against the active session's
workspace, positions a requested line, and offers **Download**. Presented file
cards, session file rows and the Host monitor Files tab download the original
through `/api/file` and the bundled Connector, as do direct `/api/file?` links
(served as downloads rather than rendered documents); the server's
`Content-Disposition` supplies the filename. See [Host files](files.md).

External http(s) links are intercepted by the client and handed to the Tauri
opener plugin's `open_url` command, which opens them in the system default
browser. For external links the remote capability grants
the scoped `opener:allow-open-url` grant (plus the notification permission
check/request/notify commands injected by Tauri's notification shim); the local
Connect screen still uses the `open_external` app command for browser hand-offs
such as Google sign-in. In a plain web browser the same client opens such links
in a new tab/window with `noopener,noreferrer`.

## Build

Prerequisites:

- Go 1.27.3, Node.js 22+ and pnpm 10.15.0 from the repository toolchain.
- Rust stable with the Tauri 2 prerequisites for the host: MSVC build tools and
  WebView2 on Windows, Xcode command line tools on macOS.
- A checkout with the vendored DSH web client under
  `src/apps/client/vendor/dsh` (it is part of this repository).

```bash
pnpm install --frozen-lockfile

# Web client + sidecar + Tauri bundle
make desktop-build
```

`make desktop-build` depends on `desktop-sidecar` and `build-client`, then runs
`tauri build` for `src/apps/shell-desktop`. Run `make desktop-sidecar` on its
own when you only need the Connector binary (for example before `tauri dev`).
Installers and app bundles are written under
`src/apps/shell-desktop/src-tauri/target/release/bundle/`:

- **Windows:** an NSIS installer configured for a per-user install
  (`currentUser`), so no administrator rights are required.
- **macOS:** an `.app` bundle and a `.dmg` (arm64 in the manual workflow).

The installers and bundles are **unsigned**. There is no code-signing or
notarization step.

For iterative UI work, run the shell in development mode:

```bash
make desktop-sidecar
pnpm --filter @waystation/desktop-shell exec tauri dev
```

`tauri dev` runs `beforeDevCommand` (`pnpm --filter @waystation/client build`)
first and serves the result through `frontendDist`; there is no Vite dev server.
The sidecar must already exist, so run `make desktop-sidecar` after changing Go
Connector code. Rebuild the client and reload when working on the server-served
UI.

## Google sign-in

Native Google sign-in is optional and configured at build time. Build the
client (and therefore the bundled Connect screen) with:

```bash
WAYSTATION_GOOGLE_DESKTOP_CLIENT_ID=... \
WAYSTATION_GOOGLE_DESKTOP_CLIENT_SECRET=... \
make desktop-build
```

`src/apps/client/build.mjs` writes those values into `client-config.js` in the
bundled client. The shell reads them from there; they are not source constants.
The desktop shell uses the vendored `tauri-plugin-google-auth` plugin for the
installed-app OAuth flow and posts the resulting ID token to
`POST /api/v1/auth/google/native`, which returns a one-time boot URL for the
normal session cookies.

- When either value is empty, the native entry point is disabled and the
  Connect screen falls back to the server's browser Google flow, which finishes
  with an 8-digit code entered back in the app.
- The desktop OAuth client is an installed-app client. Its secret is not a
  confidential server secret.
- The server must also know the desktop audience
  (`WAYSTATION_GOOGLE_DESKTOP_CLIENT_ID`) for the native token exchange, and
  must have its normal Google OIDC settings configured. See
  [Configuration](configuration.md#google-sign-in).

The Android shell uses the same build-time `client-config.js` mechanism for
`WAYSTATION_GOOGLE_ANDROID_CLIENT_ID`, but its browser hand-off returns through
the PKCE deep link; see [Android app](android.md#native-google-sign-in).

## Local data and security

- The remote web client runs with a deliberately minimal Tauri capability: only
  the scoped `opener:allow-open-url` grant for `http://` and `https://` URLs,
  plus `notification:allow-is-permission-granted`,
  `notification:allow-request-permission` and `notification:allow-notify`
  because Tauri's notification plugin injects a `window.Notification` shim into
  every webview and checks permission on load. `core:default` and the rest of
  `notification:default` are not granted to the remote page; shell execution
  stays local to the bundled Connector. External http(s) links go through the
  Tauri opener plugin's `open_url` command. The local Connect screen still uses
  the `open_external` app command for browser hand-offs such as Google sign-in.
- The security boundary for the remote page is the scoped Tauri remote
  capability, not page-script global hiding: Tauri injects
  `window.__TAURI_INTERNALS__` into remote webviews and its property cannot be
  deleted by page scripts. Non-local origins are refused custom app commands
  and core IPC by the ACL, and the remote capability grants only the scoped
  opener command plus the notification shim commands. `index.html` retains a
  private opener reference for external links. The installed desktop package
  must contain this remote capability and the opener plugin.
- The content WebView is navigation-guarded: top-level http(s) navigation is
  allowed only to the configured server origin, an origin the local Connect
  screen explicitly authorized for the current hand-off, or bundled local
  pages; custom and external schemes are not top-level navigations. The shell
  also checks committed page loads and replaces a disallowed top-level page
  with the local Connect page. Because wry does not expose every navigation
  before commit (notably POST 307/308 redirects), a disallowed request can
  begin or briefly commit before replacement; the guard is defense in depth
  and the remote capability/ACL remains the security boundary. External links
  still leave through the opener plugin.
- The Connector state directory contains its bearer token. Keep it readable only
  by the user who runs the app.
- The local settings file holds the last server origin and launch preferences,
  not the Connector token or the account session. On Unix-like hosts settings
  and the pairing record are written mode `0600`; on Windows they live in the
  per-user app config directory and inherit that profile's ACL. The Connector
  token stays in its own `state.json` (mode `0600` on Unix-like hosts).
- Exit-time server persistence requires a configured server URL and rejects
  login/register/portal, API/auth, asset, `/sw` and local URLs, so a signed-out
  page is never repromoted as the saved server.
- The server URL is user-supplied. Prefer HTTPS outside loopback/LAN and verify
  the certificate normally.

## Limitations

- Desktop installers are unsigned and not notarized.
- The current v0.1.2 release contains only the Windows x64 desktop package; the
  macOS arm64 build comes from the manual `desktop-mobile.yml` workflow, which
  uploads its `.app`/`.dmg` as workflow artifacts rather than attaching them to
  the release.
- There is no Windows service and no background Connector outside the running
  app; the app must be running (including in the tray) for its Connector to stay
  connected.
- One app instance per user: a second launch raises the existing window instead
  of starting another process.
- Changing the server stops the bundled Connector and requires an explicit
  reconnect/re-pair; an existing token is reused only for the server recorded
  in `connector-pairing.json`.
- The bundled UI is Chinese-first (`zh-CN`); English coverage is partial.
- There is no auto-update channel in this version.

## Related documentation

- [Development](development.md) — toolchain, tests, version policy, release
  procedure.
- [Android app](android.md) — the same Tauri project without a sidecar.
- [Getting started](getting-started.md) — install the server and pair the first
  Connector.
- [Configuration](configuration.md) — server and Connector settings.
- [Host files](files.md) — `/api/file` preview and download behavior.
