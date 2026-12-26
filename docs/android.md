# Android app

The Android app is built from the same Tauri 2 project as the desktop app
(`src/apps/shell-desktop`). It is a viewer and controller for a self-hosted
Waystation server: it renders the server's responsive web client and never runs
a Connector or scans local agent files on the phone.

The current preview is **Agents Waystation 0.1.3** (protocol v2). The app
version comes from [`version.json`](../version.json), and the release
`versionCode` is derived from it (`1003` for this release). Download the arm64
APK
[`waystation-0.1.3-arm64-android.apk`](https://github.com/wkcaeser/agents-waystation/releases/download/v0.1.3/waystation-0.1.3-arm64-android.apk)
from the [v0.1.3 release](https://github.com/wkcaeser/agents-waystation/releases/tag/v0.1.3).
It is a preview build for preview/testing only, signed with the project preview
(debug) key. The v0.1.3 APK is intended to use the project's retained preview
(debug) key, with the signing certificate to be verified before release; that
key differs from the key that signed the published v0.1.2 GitHub APK, so
installing v0.1.3 over v0.1.2 requires uninstalling v0.1.2 first (local app
data is cleared). If you only need hosted AW web updates, you can keep the
existing app and refresh.
Official builds default to the hosted instance
(`https://aw.wkcaeser.top`); the Server serves the web client same-origin at its
root, and the Android shell loads that page.

![Connect screen](images/connect-mobile.png)

## How it works

- `tauri.android.conf.json` replaces the desktop main window with
  `connect.html`, the local Connect screen, and explicitly disables the
  `externalBin` sidecar list.
- On first launch the Connect screen is pre-filled with the hosted instance
  (`https://aw.wkcaeser.top`) in official builds; tap **更改 / Change server** to
  use your own. The phone must be able to reach the server over HTTPS (or over
  `http://` when the server is the phone itself at `localhost`/`127.0.0.1` —
  not `::1` or other loopback aliases — which is useful only for local
  testing). Use the server's HTTPS domain for a LAN
  server; a bare hostname without a scheme is completed to `https://`. The URL is
  stored in the WebView's local storage and reused on later launches.
- After login, the WebView loads the server's web client. It is the same
  responsive UI as the browser and desktop builds, including sessions,
  approvals, steering, queueing, host monitoring and attachments.
- Later launches resume through the server's `/login` instead of a local
  "signed in" flag, so password, Google and one-time-code sign-ins all persist
  the same way. When the session is gone (expired, signed out or revoked) the
  server sends the WebView back to the Connect screen, which keeps the Google
  button and, for older servers, the 8-character code field usable — Google
  refuses OAuth inside an embedded WebView, so an expired session must not
  strand the app on the server's login form.
- The Connect page records the trusted server origin for Android. Exit-time
  server persistence is desktop-only; Android avoids calling `Webview::url()`
  on Exit because the getter can block on the UI thread. Server persistence
  requires a configured server URL and rejects login/register/portal, `/api/`,
  `/auth/`, asset, `/sw` and local pages, so a signed-out page is never
  repromoted as the saved server. Every OAuth callback (valid, invalid or
  cancelled) supersedes a previous callback/exchange and pending navigation,
  and register, Google and login async chains re-check the navigation sequence
  after every await.
- **Google sign-in can run in the system browser.** The Connect screen generates
  a PKCE verifier and state, opens
  `/api/v1/auth/google/start?app=android&redirect_uri=waystation://oauth/callback&code_challenge=…&code_challenge_method=S256&state=…`
  through the local Connect screen's `open_external` app command (Tauri opener
  plugin), and the server redirects back to the app's custom scheme after
  Google. The app exchanges the one-time code at
  `POST /api/v1/auth/app/token` and lands on
  `/auth/app/boot`, which sets the same session cookies as every other sign-in.
  Native Google sign-in is single-flight across `remember_server`, `sign_in`
  and token exchange, and the browser fallback runs only for the current
  attempt.
  The verifier stays in the Connect page's local storage, so another app that
  receives the custom-scheme URL cannot redeem the code. The browser hand-off
  needs no Google SDK, OAuth client or signing-certificate registration; Play
  services are used only by the optional native attempt described below. A
  callback that arrives before the page is ready is persisted in app-private
  `SharedPreferences` (synchronous `commit()`) with a 10-minute pending TTL,
  clears the launch Intent data, and records a bounded set of up to 8 consumed
  SHA-256 fingerprints kept for 24 hours so the same receipt cannot replay.
  Delivery uses a per-handoff token, an independent 2-second watchdog and a
  1.5-second probe fallback, waits for the exact loaded local Connect page —
  `http://tauri.localhost/connect.html` (port 80) or
  `tauri://localhost/connect.html` — is retried on Activity create/resume, and
  clears the pending receipt only after the page confirms `ok` or `reload`.
- **External links open outside the WebView.** In the remote page, http(s) links
  use the Tauri opener plugin's `open_url` command; the remote capability's
  opener grant is `opener:allow-open-url`, scoped to `http://` and `https://`
  URLs (the capability also carries only the notification permission
  check/request/notify commands injected by Tauri's Notification shim). In a
  plain web browser the same client opens a new tab/window with
  `noopener,noreferrer`. Top-level navigation is guarded by the same Tauri
  navigation plugin hook as
  the desktop shell: http(s) targets must match the configured server origin,
  an origin explicitly authorized by the local Connect screen, or bundled local
  pages; custom and other schemes are refused as top-level navigations. The
  shell also checks committed page loads and replaces a disallowed top-level
  page with the local Connect page. Because wry does not expose every
  navigation before commit (notably POST 307/308 redirects), a disallowed
  request can begin or briefly commit before replacement; the guard is defense
  in depth and the remote capability/ACL remains the security boundary.
- **Files preview in AW and save through Android's picker.** File mentions/links
  open AW's preview panel, which reads the authenticated `/api/file` route.
  Clicking a presented file card or a direct `/api/file?` link — and
  `blob:`/`data:` downloads — uses the native `AWAndroidDownload` bridge: the
  bridge opens the system **save as** picker
  (`ACTION_CREATE_DOCUMENT`), streams the response with the WebView session
  cookie into the chosen `content://` location while showing a cancelable
  progress dialog, and offers to open the saved file on completion. Failures and
  cancellation are reported explicitly; `DownloadManager` to the public
  `Download/` directory remains only as a fallback when no document provider is
  available. Files are never saved in the app's private storage.

![Mobile session view](images/web-mobile-session.png)

Builds **disable cleartext HTTP by default**. The generated Android manifest sets
`android:usesCleartextTraffic="false"` and a generated `network_security_config`
permits cleartext only for `localhost`, `127.0.0.1` and the app-local asset
origin `tauri.localhost` (the bundled Connect/settings pages are served from
that virtual origin); every user-configured server on any other host must be
reached over HTTPS (see the patch step below). The Connect screen enforces the
same rule for server addresses: it accepts `http://` only for `localhost` and
`127.0.0.1` (not `::1` or other loopback aliases) and requires `https://` for
LAN servers. Its automatic resume falls back to the credential form after 12
seconds even when an IPC step stalls; deliberate interaction with the
credentials card cancels a pending auto-resume. A deployment currently served over plain
LAN HTTP must move to TLS (or a tunnel) before Android clients can connect;
there is no cleartext opt-out for servers in the app. For local development,
use `http://127.0.0.1:8080` with a server on the phone/emulator, or expose an
HTTPS tunnel.

## Prerequisites

| Component | Version |
| --- | --- |
| JDK | 17 |
| Android SDK platform | 35 |
| Android build-tools | 35.0.0 |
| Android NDK | 27.2.12479018 |
| Rust target | `aarch64-linux-android` |
| Rust toolchain | stable, with Tauri 2 Android support |
| Node.js / pnpm | 22+ / 10.15.0 |

Set `JAVA_HOME`, `ANDROID_HOME`, and `ANDROID_NDK_HOME` for the build shell, then
add the Rust target:

```bash
export JAVA_HOME=/path/to/jdk-17
export ANDROID_HOME=/path/to/android-sdk
export ANDROID_NDK_HOME="$ANDROID_HOME/ndk/27.2.12479018"
rustup target add aarch64-linux-android
```

## Build an APK

Run from the repository root:

```bash
pnpm install --frozen-lockfile

# 1. Build the shared web client and stage it for the Android project.
pnpm --filter @waystation/client build
rm -rf src/apps/shell-desktop/src-tauri/dist
cp -R src/apps/client/dist src/apps/shell-desktop/src-tauri/dist

# 2. Generate the Android project (gen/ is gitignored) and patch it.
pnpm --filter @waystation/desktop-shell exec tauri android init --ci
node scripts/android-patch-manifest.mjs

# 3. Build the arm64 release APK with the version and versionCode.
pnpm --filter @waystation/desktop-shell exec tauri android build --apk --ci \
  --target aarch64 \
  --config '{"version":"0.1.3","bundle":{"android":{"versionCode":1003}}}'
```

`scripts/android-patch-manifest.mjs` is required before building. It:

- disables cleartext HTTP: it sets the generated
  `manifestPlaceholders["usesCleartextTraffic"]` to `"false"`, writes
  `network_security_config.xml` with a cleartext allowance limited to `localhost`
  and `127.0.0.1` (not `::1`) plus the app-local `tauri.localhost` asset origin,
  and applies
  `android:usesCleartextTraffic="false"` plus
  `android:networkSecurityConfig="@xml/network_security_config"` on the
  manifest `<application>`;
- installs the Waystation "AW" launcher icons from
  `src/apps/shell-desktop/src-tauri/icons/android`;
- adds system-bar, display-cutout and IME safe-area insets, `adjustResize`, and
  the `AWAndroidDownload` Java bridge that implements the system "save as"
  picker, cookie-bearing download streaming, progress/cancel and completion
  handling described above; the bridge is attached to every WebView because the
  workspace WebView is created after the Connect page;
- verifies the feature markers `// AW_SAFE_AREA` and `// AW_DOWNLOAD_BRIDGE`
  and reports an explicit error when expected `MainActivity` anchors (class or
  `onCreate`) are missing instead of silently skipping the patch;
- registers `waystation://oauth/callback` on `MainActivity` and wires the intent
  into the Connect page (`onCreate` for a cold start, `onNewIntent` while the app
  is running); an early callback is persisted in app-private
  `SharedPreferences` with a 10-minute pending TTL and synchronous `commit()`,
  clears the launch Intent data, and carries a bounded set of up to 8 consumed
  SHA-256 fingerprints kept for 24 hours. Delivery uses a per-handoff token,
  an independent 2-second watchdog and a 1.5-second probe fallback, waits for
  the loaded exact local Connect page
  (`http://tauri.localhost/connect.html` on port 80 or
  `tauri://localhost/connect.html`) and clears the pending receipt only after
  the page confirms `ok`/`reload`; the
  activity already uses `singleTask`, so the browser's redirect returns to the
  existing task.

The output is an unsigned APK under
`src/apps/shell-desktop/src-tauri/gen/android/app/build/outputs/apk/`. Sign it
with a keystore before installing:

```bash
APK=$(find src/apps/shell-desktop/src-tauri/gen/android/app/build/outputs/apk \
  -name '*release-unsigned.apk' | head -1)
"$ANDROID_HOME/build-tools/35.0.0/apksigner" sign \
  --ks "$HOME/.android/debug.keystore" \
  --ks-pass pass:android --key-pass pass:android \
  --ks-key-alias androiddebugkey \
  --out "${APK%-unsigned.apk}-signed.apk" "$APK"
```

For a local test key, create `$HOME/.android/debug.keystore` with `keytool`:

```bash
keytool -genkeypair -keystore "$HOME/.android/debug.keystore" \
  -storepass android -keypass android -alias androiddebugkey \
  -dname "CN=Android Debug,O=Agents Waystation,C=US" \
  -keyalg RSA -keysize 2048 -validity 10000
```

Keep the same key for every build you want to upgrade in place: Android rejects
an APK signed by a different key.

## Native Google sign-in

The Connect screen can use Android Credential Manager for Google sign-in. Build
the client with the Web OAuth client ID as
`WAYSTATION_GOOGLE_ANDROID_CLIENT_ID`; the server validates the ID token against
its Google Web client ID. Devices whose Google Play services predate Credential
Manager fall back to the classic `GoogleSignIn` intent automatically (the plugin
is vendored under `src/apps/shell-desktop/src-tauri/plugins/` for that reason).
When neither Play services API can run — or the build leaves the variable empty
— the app falls back to the browser PKCE hand-off above, which returns through
the `waystation://oauth/callback` deep link. The 8-character code page remains
available for older servers. See [Configuration](configuration.md#google-sign-in).

## Install

```bash
adb install -r path/to/app-release-signed.apk
```

Sideloading from a file manager also works if the device allows installing
unknown apps. If the signing key changed, uninstall the old app first; its local
server URL and WebView data will be lost. The v0.1.3 APK is intended to use the
project's retained preview (debug) key, which differs from the published v0.1.2
GitHub APK key, so installing v0.1.3 over v0.1.2 requires uninstalling v0.1.2
first. If you only need hosted AW web updates, keep the existing app and
refresh.

## CI preview

`.github/workflows/desktop-mobile.yml` is a manual `workflow_dispatch` workflow
with a `target` input (`all`, `both`, `windows`, `android`, or `macos`; all and
both build every platform job). The Android job:

- installs JDK 17, SDK 35, build-tools 35.0.0 and NDK 27.2.12479018;
- derives `version` and `versionCode` from `version.json`
  (`major * 1e6 + minor * 1e3 + patch`, so `1003` for `0.1.3`);
- restores a shared debug keystore from the
  `ANDROID_DEBUG_KEYSTORE_BASE64` repository secret, or generates an ephemeral
  debug key when the secret is unset; the published v0.1.3 APK is intended to
  use the project's retained preview key, with the signing certificate to be
  verified before release;
- builds the arm64 APK, signs it, and uploads the
  `waystation-android-preview` artifact. The published v0.1.3 asset is
  `waystation-0.1.3-arm64-android.apk`.

The artifact is signed with a preview (debug) key and intended for
**preview/testing only**, not for distribution. When the secret is unset, each
run uses a different ephemeral key, so builds from different runs cannot
upgrade each other. The workflow does not produce an iOS build.

The Android shell loads the web client served by the Server, so server and web
client updates do not require a new APK: refresh/restart the app to load the
current web client. Install a new APK only when the native shell changes; there
is no Connector sidecar on Android. External links in the remote client require
an APK that includes the remote opener capability and the Tauri opener plugin.

## Versioning

Android `versionCode` is derived in CI, not stored in `tauri.conf.json`. It must
never decrease, because Android refuses to install a lower `versionCode` over an
existing app. For 0.1.3 the value is `1003`; the formula
(`major * 1e6 + minor * 1e3 + patch`) and the mirrored version literals are
described in [Development](development.md#version-policy).

## Limitations

- The preview artifact uses a preview (debug) signing key, not a
  production-signed release.
- CI builds arm64 only. Other ABIs require adding the Rust target and running the
  same recipe locally.
- No iOS build.
- No native push notifications: there is no FCM integration, so the shell does
  not deliver notifications while the app is not running.
- No Connector sidecar on Android; the phone is a viewer/controller, not a host.
- No cleartext for LAN servers: `http://` is accepted only for
  `localhost`/`127.0.0.1` server addresses, not `::1` or other loopback aliases
  (the WebView additionally permits
  cleartext only for its own bundled `tauri.localhost` asset origin), so a
  legacy plain-HTTP LAN deployment needs TLS or a tunnel (or local port
  forwarding for development).
- The UI is Chinese-first (`zh-CN`); English coverage is partial.
- Downloads are written to the destination chosen in the system "save as" picker
  (falling back to `DownloadManager`'s public `Download/` directory), not to the
  app's private storage.

## Related documentation

- [Desktop app](desktop.md) — the Tauri build with the bundled Connector.
- [Development](development.md) — toolchain, release procedure, tests.
- [Getting started](getting-started.md) — server installation and pairing.
- [Configuration](configuration.md) — server settings, including allowed origins.
- [Host files](files.md) — `/api/file` and Android download behavior.
