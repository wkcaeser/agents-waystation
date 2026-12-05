# Android app

The Android app is built from the same Tauri 2 project as the desktop app
(`src/apps/shell-desktop`). It is a viewer and controller for a self-hosted
Waystation server: it renders the server's responsive web client and never runs
a Connector or scans local agent files on the phone.

![Connect screen](images/connect-mobile.png)

## How it works

- `tauri.android.conf.json` replaces the desktop main window with
  `connect.html`, the local Connect screen, and explicitly disables the
  `externalBin` sidecar list.
- On first launch the Connect screen is pre-filled with the hosted instance
  (`https://aw.wkcaeser.top`) in official builds; tap **更改 / Change server** to
  use your own. The phone must be able to reach the server: `http://127.0.0.1:8080`
  means the phone itself, so use the server machine's LAN address or an HTTPS
  domain. The URL is stored in the WebView's local storage and reused on later
  launches.
- After login, the WebView loads the server's web client. It is the same
  responsive UI as the browser and desktop builds, including sessions,
  approvals, steering, queueing, host monitoring and attachments.

![Mobile session view](images/web-mobile-session.png)

Builds enable cleartext HTTP for LAN/loopback servers by patching the generated
Gradle manifest placeholder (see the patch step below). Use HTTPS for anything
beyond a trusted local network.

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
  --config '{"version":"0.1.2","bundle":{"android":{"versionCode":1002}}}'
```

`scripts/android-patch-manifest.mjs` is required before building. It:

- sets the generated
  `manifestPlaceholders["usesCleartextTraffic"]` to `"true"` so a LAN
  `http://` server works (the template's release default is `false`);
- installs the Waystation "AW" launcher icons;
- adds system-bar/IME safe-area insets, the DownloadManager/MediaStore download
  bridge, and `adjustResize` so the composer stays above the keyboard.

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
its Google Web client ID. Leave the variable empty to use the server's browser
Google flow instead. See [Configuration](configuration.md#google-sign-in).

## Install

```bash
adb install -r path/to/app-release-signed.apk
```

Sideloading from a file manager also works if the device allows installing
unknown apps. If the signing key changed, uninstall the old app first; its local
server URL and WebView data will be lost.

## CI preview

`.github/workflows/desktop-mobile.yml` is a manual `workflow_dispatch` workflow
with a `target` input (`both`, `windows`, or `android`). The Android job:

- installs JDK 17, SDK 35, build-tools 35.0.0 and NDK 27.2.12479018;
- derives `version` and `versionCode` from `version.json`
  (`major * 1e6 + minor * 1e3 + patch`, so `1002` for `0.1.2`);
- restores a shared debug keystore from the
  `ANDROID_DEBUG_KEYSTORE_BASE64` repository secret, or generates an ephemeral
  debug key when the secret is unset;
- builds the arm64 APK, signs it, and uploads the
  `waystation-android-preview` artifact.

The artifact is **debug-signed and intended for preview/testing only**, not for
distribution. When the secret is unset, each run uses a different ephemeral key,
so builds from different runs cannot upgrade each other. The workflow does not
produce an iOS build.

## Versioning

Android `versionCode` is derived in CI, not stored in `tauri.conf.json`. It must
never decrease, because Android refuses to install a lower `versionCode` over an
existing app. The formula and the mirrored version literals are described in
[Development](development.md#version-policy).

## Limitations

- The preview artifact is debug-signed, not a production-signed release.
- CI builds arm64 only. Other ABIs require adding the Rust target and running the
  same recipe locally.
- No iOS build.
- No native push notifications: there is no FCM integration, so the shell does
  not deliver notifications while the app is not running.
- No Connector sidecar on Android; the phone is a viewer/controller, not a host.
- The UI is Chinese-first (`zh-CN`); English coverage is partial.
- Downloads are handed to Android's DownloadManager/MediaStore rather than saved
  inside the app's private storage.

## Related documentation

- [Desktop app](desktop.md) — the Tauri build with the bundled Connector.
- [Development](development.md) — toolchain, release procedure, tests.
- [Getting started](getting-started.md) — server installation and pairing.
- [Configuration](configuration.md) — server settings, including allowed origins.
