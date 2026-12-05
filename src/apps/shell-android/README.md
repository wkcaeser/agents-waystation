# Android shell

This directory is a pointer only; the Android build is generated from the Tauri
project in `src/apps/shell-desktop`. Full behaviour, prerequisites, CI preview
signing and limitations are documented in
[docs/android.md](../../../docs/android.md). Toolchain and release details are in
[docs/development.md](../../../docs/development.md).

## Build recipe

Run from the repository root with JDK 17, Android SDK 35, build-tools 35.0.0,
NDK 27.2.12479018 and the `aarch64-linux-android` Rust target installed:

```bash
pnpm install --frozen-lockfile
pnpm --filter @waystation/client build
rm -rf src/apps/shell-desktop/src-tauri/dist
cp -R src/apps/client/dist src/apps/shell-desktop/src-tauri/dist
pnpm --filter @waystation/desktop-shell exec tauri android init --ci
node scripts/android-patch-manifest.mjs
pnpm --filter @waystation/desktop-shell exec tauri android build --apk --ci \
  --target aarch64 \
  --config '{"version":"0.1.2","bundle":{"android":{"versionCode":1001}}}'
```

Sign the resulting `*-release-unsigned.apk` with `apksigner` before installing
with `adb install -r`. Use the same signing key for later builds, and never
decrease the `versionCode`. See [docs/android.md](../../../docs/android.md) for the
signing command, CI preview details and the no-sidecar/no-native-push
limitations.
