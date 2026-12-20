# Host files

Waystation streams a file from a connected Host to the browser or a packaged
client. The same transport powers the **Files** tab of the Host monitor, the
`/api/file` and `/api/v1/files` proxy used by session downloads, and the
file preview in the web client.

## Download flow

1. The client requests `GET /api/file?path=<absolute-path>`; the equivalent
   `GET /api/v1/files` route is registered with the same handler. `path` is
   required and must be absolute. Optional `sessionId` and `hostId` parameters
   select a Host: `sessionId` resolves through session aliases and requires that
   session's Host, `hostId` must be an unrevoked Host owned by the signed-in
   account, and without either the Server tries the account's online Hosts in
   most-recently-seen order.
2. The Server checks that the Host advertises `host.file.v1` and sends a
   `HostFileRequest` over the authenticated Connector WebSocket. Hosts without
   the capability are skipped. If no Host is online or none can serve the file,
   the request fails with `404 not_found` or `502 file_download_failed`.
3. The Connector accepts only an absolute path, and only when the cleaned path
   is inside one of its configured `--workspace-root` values (or, when
   `sessionId` is supplied, the scanned session's working directory). The open
   goes through `os.OpenRoot`, so a symlink or path traversal that resolves
   outside the selected root is rejected even when the lexical path looked
   allowed. It rejects a path outside those roots with `file_forbidden`, a
   missing or non-regular file with `file_not_found`/`file_read_failed`, and an
   offset past the end of the file with `file_range`. Each request opens the
   file and seeks to an offset, so the file is sent in chunks of at most 1 MiB
   without reading it from the beginning on every chunk.
4. The Server writes the chunk metadata and bytes to the response with
   `Content-Disposition: attachment`, the Connector-detected content type (or
   `application/octet-stream`), `X-Content-Type-Options: nosniff`, and
   `Content-Length` when the reported size fits the cap.

A single download is capped at 256 MiB, and each chunk request times out after
25 seconds.

Open and stat both use `os.OpenRoot`: a symlink inside an allowed root that
resolves outside it is rejected instead of being followed out of the tree. The
batch stat request used by the session file list below carries no session id in
the protocol, so it is bounded to the configured workspace roots only; a file
that exists only because it was resolved through the session's working
directory can still be downloaded (the download request carries `sessionId`)
but may be dropped from the filtered session file list.

## Clients

- **Web and desktop:** the web client previews and downloads files through the
  authenticated `/api/file` proxy. Clicking a DSH 0.3 file resource
  (`dsh-resource://file/...`, opened through `sidebarRight.openResource`), a
  Markdown `fileMention`/`fileLink` button, or an inline Unix-style absolute
  path label in the conversation opens AW's own preview panel instead of the
  stock document-preview tab. Relative labels are resolved against the active
  session's working directory; resource addresses carry an absolute path or a
  session-scoped path. The panel renders text and images inline, has a
  **Download** action that saves the original through `/api/file`, scrolls text
  to the requested line from `:12`, `#L12` or a resource `line` parameter, and
  tells the user to download anything that is neither text nor an image. It is
  fixed to the right and sized `min(620px, 100vw - 24px)`, so it fits phone
  widths. Presented file cards from the stock DSH deliverables UI download the
  original path through `/api/file` when clicked; the Server's
  `/api/present.host` probe reports that no Host file manager is available, so
  the card does not show a misleading desktop error.
- **Android:** the shell attaches a native download bridge to every WebView,
  including the workspace WebView created after the Connect page. A file card or
  an `/api/file` link calls `AWAndroidDownload.downloadUrl` with an absolute URL,
  and the WebView's `DownloadListener` is wired to the same path. The bridge
  opens the system **save as** picker (`ACTION_CREATE_DOCUMENT`): the user
  chooses any folder or storage provider, the transfer streams into the chosen
  `content://` location with the WebView session cookie, a progress dialog can
  cancel it, and a completion dialog offers to open the result. Failures and
  cancellation are reported explicitly. `blob:`/`data:` links write their bytes
  through `AWAndroidDownload.saveBase64` to the same picker. The fixed
  `Download/` directory via `DownloadManager` remains only as a fallback when no
  document provider can be shown.

The Host monitor's **Files** tab accepts an absolute Host path for a direct
download (it passes `hostId`), and session file rows expose a **Download**
action (they pass `sessionId`).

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
  `command`): path-like tokens with a 1–8 character extension are extracted,
  resolved against the command's `cd` directory (starting from the session
  working directory), and kept only when the resulting absolute path is beneath
  that session working directory. `.log`, `.lock`, `.map`, `.tmp`, `.tar`,
  `.gz`, `.crt`, `.env`, `.pem` and `.key` files, and paths under
  `node_modules`, `.git`, `dist`, `target`, `build` and `.cache`, are dropped.

A non-shell tool that only reads a path is not listed: an entry needs a
file-write, edit or patch payload. A shell command with a concrete path-like
token is listed whether it writes or reads the file. Before returning, the
Server asks the Host's Connector to stat the candidates and keeps only files
that still exist and changed during the session (a one-hour grace before the
session start is allowed). That stat request is bounded to the Connector's
workspace roots (not the session working directory, because the protocol
request has no session id), uses the same symlink-safe containment as
downloads, and returns the unfiltered list if the request itself is
unavailable.

The derived list is stored in the `session_files` table, so it survives the
event window evicting the `tool/call` events that produced it. It is deleted
when the session's retained log is reclaimed for inactivity or the global event
budget, and when the session is deleted.

## Related documentation

- [API](api.md) — endpoint signatures and error codes.
- [Host monitoring](monitoring.md) — the Host dialog that owns the Files tab.
- [Architecture](architecture.md) — how file chunks travel over WTP v2.
