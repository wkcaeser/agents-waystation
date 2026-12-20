# Source layout

```text
src/
├── apps/
│   ├── client/              # React client, aw.services, build.mjs, vendored DSH web shell
│   ├── shell-desktop/       # Tauri 2 desktop app with the Connector sidecar
├── packages/
│   ├── protocol/            # Protobuf definitions + generated Go/TS bindings
│   └── client-core/         # transport, resume and event-fold logic, no React
└── services/
    ├── server/              # Go Server, HTTP API, WTP v2, embedded SQL migrations
    └── connector/           # Go Connector, native adapters, metrics, file streaming
```

| Path | Contents |
| --- | --- |
| `src/services/server/cmd` | Operational binaries: `waystation-server` (with the `registration-code` subcommand), `dbadmin`, `eventadmin` and `v2probe` |
| `src/services/server/cmd/waystation-server` | Server entry point |
| `src/services/server/internal` | Config, auth, portal, REST handlers, WebSocket hub, session/event storage, queue, attachments, push, host metrics, audit log |
| `src/services/server/internal/migrations` | PostgreSQL migrations, embedded in the binary and applied at startup |
| `src/services/connector/cmd/waystation-connector` | Connector entry point (`run`, `pair`, `doctor`, `status`, `service`, `self-uninstall`) |
| `src/services/connector/internal` | Codex/Claude/DSH/ACP adapters, native session scanning, event synthesis, SQLite index and outbox, host metrics, file chunks, child-environment filtering and runtime status |
| `src/packages/protocol/proto` | `waystation.v2` protobuf definitions |
| `src/packages/protocol/gen` | Generated Go and TypeScript bindings (tracked) |
| `src/packages/client-core` | Transport, resume and event-fold logic without React |
| `src/apps/client/src` | `aw.services` entry (`aw-services.client.ts`), Waystation UI surfaces and client services under `src/apps/client/src/services/` |
| `src/apps/client/src/aw-services/` | Focused modules composing the integration layer: routing/URL sync, slot lifecycle, push settings, accessibility, file preview, hosts, selection, approval/question UI and remote streams |
| `src/apps/client/vendor/dsh` | Vendored DeepSeek Harness web shell and packages |
| `src/apps/client/connect.html`, `shell.html`, `settings.html` | Shell-only Connect screen, frameless title bar and local settings |
| `src/apps/shell-desktop/src-tauri` | Rust host, tray/window code, Connector sidecar supervision, origin/pairing trust rules (`src/trust.rs`) and the content WebView navigation guard |

The desktop app is a Tauri 2 shell that bundles the Go Connector as an
`externalBin` sidecar and starts it from Rust. The Android app uses the same
Tauri project with an empty `externalBin` list and only loads the configured
server's web client.

See [Architecture](../docs/architecture.md) for the protocol and data model,
[Development](../docs/development.md) for the build and test workflow, and the
[integration test guide](../e2e/README.md) for the Playwright stack.
