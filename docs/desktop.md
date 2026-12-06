# Desktop app

The desktop app is a Tauri 2 shell for Windows and macOS. It is a viewer and
controller for a Waystation server: it does not run an agent in the cloud and it
does not reimplement the web UI. It opens the same web client the server serves,
and it bundles a Go Connector so the machine it runs on can host agent sessions.

![Connect screen](images/connect-desktop.png)

## How it starts

The app product name is **Agents Waystation** and its bundle identifier is
`com.wkcaeser.waystation`. The current preview is version `0.1.1` from
`version.json`.

1. The frameless main window loads the bundled `shell.html`: title bar, window
   controls, tray menu and application menu.
2. If a server was used before, the shell opens it directly in a content
   webview below the title bar. Otherwise it shows the bundled `connect.html`
   screen (pictured above). Official builds pre-fill the hosted instance
   (`https://aw.wkcaeser.top`); **Change server** points the app at your own
   deployment.
3. After login, the content webview stays on the server's web client. Closing
   the window hides the app to the tray; clicking the tray icon (or **Show** in
   its menu) restores and focuses the window, and **Quit** really exits it. The
   Windows installer stops the app and the Connector before extracting, so
   upgrading while either is running no longer fails on locked executables.

The Connect screen stores the server URL in the shell's local storage, so the
next launch reconnects to the same server. The resume goes through the server's
`/login` route rather than a local "signed in" flag, so every sign-in method
(password, Google, one-time code) is remembered the same way: a still-valid
session opens the workspace directly, and an expired one returns to the Connect
screen instead of showing the server's login form inside the WebView. **App →
Change server** returns to the Connect screen at any time. Loopback and LAN URLs
such as `http://127.0.0.1:8080` or `http://192.168.1.20:8080` are accepted; use
HTTPS for anything reachable beyond your own network.

![Session view](images/web-session.png)

## Bundled Connector

Desktop builds include the Go Connector as a Tauri sidecar. `scripts/build-sidecar.sh`
compiles it into `src/apps/shell-desktop/src-tauri/binaries/waystation-connector-<target-triple>`,
which is what the `externalBin` entry in `tauri.conf.json` expects.

- The shell starts the sidecar after login with `--server <origin>` and
  `--host-kind desktop`. On first use it mints a pairing code through the
  logged-in server session and passes it as `--pair-code`; the Connector then
  persists its token in `~/.waystation/connector`.
- The Connector runs only while the app process is alive and the content view
  is on a logged-in workspace. Signing out stops it; hiding the window to the
  tray keeps it running.
- **Settings** (title-bar menu or `Ctrl+,`) opens the local `settings.html`
  window. Its Connector pane shows the current status and the harnesses detected
  on this machine, offers **Reconnect**, and reflects the automatic start/stop
  lifecycle (start after login, stop on sign-out or quit). The same window
  exposes the local launch preferences (start at login and silent start,
  implemented on Windows) and account sign-out. Settings are stored in the
  Tauri app config directory and never synced to the server.
- There is no Windows service and no separate Connector install. Per-user
  startup is an `HKCU\...\Run` entry written only when the user enables it. A
  native Windows service wrapper is not implemented.

The Connector sidecar is a desktop-only component. The Android build has no
sidecar and never scans local agent files; see [Android app](android.md).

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
- **macOS:** an `.app` bundle and a `.dmg`.

The installers and bundles are **unsigned**. Windows SmartScreen and macOS
Gatekeeper will warn about an unknown publisher; there is no code-signing or
notarization step in this release.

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
Android builds use the same mechanism with `WAYSTATION_GOOGLE_ANDROID_CLIENT_ID`
(see [Android app](android.md)).

- Empty values disable the native entry point and the Connect screen falls back
  to the server's browser Google flow, which finishes with an 8-digit code
  entered back in the app.
- The desktop OAuth client is an installed-app client. Its secret is not a
  confidential server secret.
- The server must also know the desktop audience
  (`WAYSTATION_GOOGLE_DESKTOP_CLIENT_ID`) for the native token exchange, and
  must have its normal Google OIDC settings configured. See
  [Configuration](configuration.md#google-sign-in).

## Local data and security

- The remote web client runs with a deliberately minimal Tauri capability
  (core and notification permissions); shell execution stays local to the
  bundled Connector, and external http(s) links open in the system browser.
- The Connector state directory contains its bearer token. Keep it readable only
  by the user who runs the app.
- The server URL is user-supplied. Prefer HTTPS outside loopback/LAN and verify
  the certificate normally.

## Limitations

- Desktop installers are unsigned and not notarized.
- There is no macOS CI job. macOS builds are produced manually, so a release may
  lag the Windows artifact.
- There is no Windows service and no background Connector outside the running
  app; the app must be running (including in the tray) for its Connector to stay
  connected.
- One app instance per user: a second launch raises the existing window instead
  of starting another process.
- The bundled UI is Chinese-first (`zh-CN`); English coverage is partial.
- There is no auto-update channel in this version.

## Related documentation

- [Development](development.md) — toolchain, tests, version policy, release
  procedure.
- [Android app](android.md) — the same Tauri project without a sidecar.
- [Getting started](getting-started.md) — install the server and pair the first
  Connector.
- [Configuration](configuration.md) — server and Connector settings.
