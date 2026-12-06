# Changelog

All notable user-visible changes are documented here. The format follows
[Keep a Changelog](https://keepachangelog.com/en/1.1.0/), and this project uses
[Semantic Versioning](https://semver.org/).

## [0.1.1] - 2026-12-06

First public preview release.

### Added

- **Packaged clients default to the hosted instance.** The Windows/macOS
  desktop app and the Android app open the Connect screen pointed at
  `https://aw.wkcaeser.top`, so a fresh download can sign in without typing a
  server address. Fork builds can override it with
  `WAYSTATION_DEFAULT_SERVER_URL`.
- **Android Google sign-in hand-off through a PKCE deep link.** The Connect
  screen opens the system browser with a PKCE challenge; after Google the server
  redirects to `waystation://oauth/callback` with a one-time code, and the app
  exchanges it at `POST /api/v1/auth/app/token` for the normal
  `/auth/app/boot` ticket. Sign-in does not depend on the native Play services
  API or on typing the 8-character code. The 8-character page remains for older
  servers and older app builds.
- **Android downloads choose their destination.** File cards and download
  links open the system "save as" picker (any folder or storage provider); a
  progress dialog tracks the transfer, a completion dialog offers to open the
  result, and failures or cancellation are reported explicitly.

### Changed

- **Every sign-in method resumes through the server.** The Connect screen no
  longer records a local "signed in" flag per method; it navigates to the
  server's `/login`, and the session cookie decides whether to open the
  workspace or hand the WebView back to the Connect screen (`?resume=failed`).
- **The Windows installer stops a running app and Connector before extracting,**
  so an upgrade no longer fails with "Error opening file for writing" while
  either process holds the executable open.
- **The desktop tray icon restores the hidden window again**, including the tray
  menu's show/change-server actions, sign-out and shutdown persistence; a
  Windows topmost toggle brings the restored window to the foreground.
- **The title-bar app menu is a native popup** instead of an HTML dropdown that
  the content WebView covered, so it is no longer clipped, and the redundant
  "Agents Waystation" text next to the logo is gone.
- **Changing servers is reversible.** "更改服务器…" remembers the workspace you
  came from, and the Connect screen now offers **返回工作台**, returning to that
  workspace with the existing session instead of requiring another sign-in.
- The composer's model / reasoning-effort pill refreshes immediately after
  "Apply" instead of keeping the previous selection until the next launch.

### Fixed

- Android Google sign-in falls back from Credential Manager to the legacy
  `GoogleSignIn` intent and then to the browser flow instead of failing on
  older Play services.
- Android file downloads attach the native bridge to every WebView (the
  workspace WebView is created after the Connect page), use absolute URLs for
  `DownloadManager`, and keep the real file name instead of "file".

[0.1.1]: https://github.com/wkcaeser/agents-waystation/releases/tag/v0.1.1
