# Support

Agents Waystation is a developer preview (protocol v2) maintained on a
best-effort basis. See the [latest release](https://github.com/wkcaeser/agents-waystation/releases/latest)
for downloads. There is no commercial support and no
response-time guarantee. Please use the channel that matches your question so
the answer stays searchable for others.

## Where to ask

| You need | Where |
| --- | --- |
| A usage question, setup help, or an idea to discuss | [GitHub Discussions](https://github.com/wkcaeser/agents-waystation/discussions) |
| A reproducible bug | Open an issue with the **Bug** template (required fields included) |
| A concrete behavior change or feature | Open an issue with the **Feature** template |
| A security vulnerability | Report privately — see [SECURITY.md](SECURITY.md); never in a public issue |
| Documentation | Start at [docs/README.md](docs/README.md) |

Before opening an issue, search existing issues and discussions, and read
[docs/getting-started.md](docs/getting-started.md),
[docs/configuration.md](docs/configuration.md), and
[docs/operations.md](docs/operations.md). Many setup problems are configuration
problems (server URL, allowed origins, Redis availability, reverse-proxy
headers).

## What to include

The faster a report is reproducible, the faster it can be fixed. Include:

- **Version.** The client version shown next to the product name in the sidebar,
  the release tag you installed, and the Server/Connector version. For the API
  and protocol version, `GET /api/v1/meta` returns `apiVersion`,
  `protocolVersion`, capabilities, and the server time.
- **Deployment.** How the Server runs (Docker Compose, binary, or the hosted
  instance), whether it is behind a reverse proxy, and whether Redis is
  configured. For a desktop/Android problem, say whether the failure is in the
  native shell/Connector or in the server-served web client.
- **Operating system and shell.** OS and version, browser or desktop/mobile app
  version, and the device you are on (desktop, phone, tablet).
- **Harness.** Which agent harness the Connector is driving (Codex, Claude Code,
  DeepSeek Harness, or an ACP agent) and its version.
- **Connector diagnostics.** The output of
  `waystation-connector doctor --json` (or `doctor --offline --json` when the
  Server is unreachable). Remove tokens, pairing codes, cookies, hostnames, and
  user content first; the important parts are the `checks` and `summary` fields.
- **Reproduction steps.** What you did, what you expected, and what happened,
  with exact error text. Redact screenshots.

Do not paste access tokens, refresh cookies, pairing codes, private keys,
production addresses, or other people's content. If you are unsure whether
something is sensitive, redact it; a maintainer can ask for more.

## What is out of scope

- Bugs in third-party harnesses or their CLIs that do not involve Waystation
  code — report them upstream.
- Custom forks, modified deployments, and unsupported platform combinations.
- Requests for guaranteed response times, SLAs, or private consulting.
- Security reports made in public (see [SECURITY.md](SECURITY.md)).
- Feature work that has not been agreed in an issue; see
  [CONTRIBUTING.md](CONTRIBUTING.md) for the contribution path.

## Maintainer contact

- Public: GitHub issues and [Discussions](https://github.com/wkcaeser/agents-waystation/discussions).
- Security: GitHub private vulnerability reporting per [SECURITY.md](SECURITY.md).
- Conduct: `conduct@example.com` (handled privately, per
  [CODE_OF_CONDUCT.md](CODE_OF_CONDUCT.md)).
