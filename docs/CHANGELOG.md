# Agents Waystation changelog

[简体中文](CHANGELOG.zh-CN.md)

This is the repository's chronological record of feature changes and their
reasons. Add a dated entry under **Unreleased**, newest first, then group entries
under the released AW version when shipped. In the same change, update the
[current project feature architecture](architecture.md#current-feature-map)
or its relevant feature detail. Use the [release notes](releases/v0.1.1.md)
for version-specific downloads and installation instructions.

## Unreleased

## 0.1.1 preview — 2026-12-20 refresh

### 2026-12-20

- Fixed the active reasoning indicator in the embedded DSH Web client to show
  the Agents Waystation glyph while keeping the stock running status, timer,
  and holding behavior. The chat component renders this glyph separately from
  the sidebar and hero brand slots; the build fails if the upstream render site
  changes, so a future vendor upgrade cannot restore the whale unnoticed.
- Added a living inventory of embedded DSH Web changes and client features,
  an architecture diagram, and a feature-by-feature upgrade checklist. This
  makes DSH compatibility changes visible and checkable even when the new
  upstream bundles build and boot successfully. The architecture, client
  inventory, upgrade checklist, and Change Log have English and Simplified
  Chinese editions.

## 0.1.1 preview — 2026-12-19

The first release recorded in this repository's history is [`v0.1.1`](https://github.com/wkcaeser/agents-waystation/releases/tag/v0.1.1).

- Shipped the self-hosted Server and Connector with WTP v2 session streaming,
  synchronization and durable queued sends for Codex CLI, Claude Code, DeepSeek
  Harness and ACP agents. Native session files remain authoritative; the Server
  mirrors events and can rebuild damaged windows.
- Embedded DSH Web `0.3.0-rc.3` with a reproducible package/shell mirror,
  replayable changes for direct chunk URLs, failed queue rows and steering
  gates, and AW's own protocol/session, workspace and branding adapters.
- Added Host-backed harness/model selection, including live Codex catalogs,
  provider grouping/search and a phone picker sheet. Kept Stop available while
  running even for harnesses that cannot steer.
- Supported bounded history with anchored older-turn loading, attachments and
  historical images, in-app Markdown file previews, authenticated Host file
  downloads and OS-browser links in the native shells.
- Included account registration and verification, Host pairing, browser push
  and Host monitoring, plus Windows/macOS desktop shell support and an Android
  preview shell. Android includes a browser OAuth deep link and system save-as
  downloads. See the [0.1.1 release notes](releases/v0.1.1.md) for asset
  availability and preview limitations.
