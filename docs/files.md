# Host files

Waystation streams a file from a connected Host to the browser or the Android
shell. The same transport powers the **Files** tab of the Host monitor, the
stock web client's `/api/file?path=...` links, and session-file downloads.

## Download flow

1. The client requests `GET /api/file?path=<absolute-path>` (or the equivalent
   `/api/v1/files`). Optional `hostId` and `sessionId` parameters select a Host.
   Without them, the Server tries the user's online Hosts in most-recently-seen
   order.
2. The Server checks that the Host advertises `host.file.v1` and sends a
   `HostFileRequest` over the authenticated Connector WebSocket.
3. The Connector verifies that the path is absolute and inside one of its
   configured workspace roots (or the selected session's working directory),
   then streams the file in chunks of at most 1 MiB. Chunk requests carry an
   offset, so a download can continue without re-reading the whole file.
4. The Server writes the chunks to the response with
   `Content-Disposition: attachment`, the detected content type and
   `X-Content-Type-Options: nosniff`.

A single download is capped at 256 MiB. Requests time out after 25 seconds per
chunk; if a Host fails or lacks the capability, the Server tries the next
candidate and finally returns `502 file_download_failed`.

Paths are never resolved against an arbitrary root: the Connector rejects a
path outside its allowed roots with `file_forbidden`, a missing file with
`file_not_found`, and an offset past the end with `file_range`.

## Clients

- **Web and desktop:** the browser or WebView downloads the response; the
  Server's `Content-Disposition` keeps the original filename, and presented file
  cards download the original through the same route instead of opening the
  sidebar preview.
- **Android:** the shell installs a native download bridge on every WebView
  (the workspace WebView is created after the Connect page). A card click or an
  `/api/file` link calls `AWAndroidDownload.downloadUrl` with an absolute URL,
  and the bridge opens the system **save as** picker
  (`ACTION_CREATE_DOCUMENT`): the user chooses any folder or storage provider,
  the transfer streams into the chosen `content://` location with the WebView
  session cookie, a progress dialog can cancel it, and a completion dialog
  offers to open the result. Failures and cancellation are reported explicitly.
  `blob:`/`data:` links write their bytes to the same picker. The fixed
  `Download/` directory via `DownloadManager` remains only as a fallback when no
  document provider is available.

The Host monitor's **Files** tab accepts an absolute Host path for a direct
download, and session file rows expose a **Download** action.

## Session file list

`GET /api/v1/sessions/{id}/files` returns up to 30 file references derived from
the session's tool calls, newest turn first:

```json
{"files":[{"path":"/home/user/project/src/app.ts","name":"app.ts","turnId":"...","turnIndex":4}]}
```

The list is built from every Harness kind, not from one vendor's naming:

- Direct writer/editor tool calls: names matched case-insensitively by
  substring, including `write`, `edit`, `multiedit`, `notebookedit`,
  `apply_patch`, `patch`, `create_file`, `write_file`, `replace_file` and the
  common `str_replace`/`insert`/`append`/`move`/`copy`/`rename` variants.
- Patch bodies: `*** Add File:` / `*** Update File:` headers and `+++ b/...`
  diff headers inside an editor or patch payload.
- Shell commands (`bash`, `shell`, `exec`, `terminal`, `run_command`,
  `command`): path-like tokens are extracted, resolved against the command's
  `cd` directory, and filtered to plausible source and artifact extensions.
  Logs, lock files, certificates, environment files, `node_modules`, `.git`,
  `dist`, `target`, `build` and cache directories are ignored.

A non-shell tool that only reads a path is not listed: an entry needs a
file-write, edit or patch payload. A shell command with a concrete path-like
token is listed whether it writes or reads the file. Before returning, the
Server asks the Host's Connector to stat the candidates and keeps only files that
still exist and changed during the session (a one-hour grace before the session
start is allowed); if that stat request is unavailable, the unfiltered list is
returned.

The derived list is stored in the `session_files` table, so it survives the
event window evicting the `tool/call` events that produced it. It is deleted
with the session.

## Related documentation

- [API](api.md) — endpoint signatures and error codes.
- [Host monitoring](monitoring.md) — the Host dialog that owns the Files tab.
- [Architecture](architecture.md) — how file chunks travel over WTP v2.
