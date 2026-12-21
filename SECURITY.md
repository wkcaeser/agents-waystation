# Security policy

## Supported versions

This is a developer preview (protocol v2). Security fixes target the
[latest 0.1.x release](https://github.com/wkcaeser/agents-waystation/releases/latest)
and the current `main` branch.

| Version | Supported |
| --- | --- |
| Latest 0.1.x preview | Yes |
| Older releases | No |

## Reporting a vulnerability

Report privately through GitHub's private vulnerability reporting: open
[Security → Advisories → Report a vulnerability](https://github.com/wkcaeser/agents-waystation/security/advisories/new)
on this repository. Do not open a public issue, discussion, or pull request that
describes a vulnerability.

Please include:

- the affected version, commit, or release tag, and the component (Server,
  Connector, web client, desktop/Android shell);
- a description of the impact and who can exploit it;
- reproduction steps or a proof of concept, with tokens, cookies, keys, user
  content, and private hostnames redacted;
- any suggested fix or mitigation.

Do not paste live credentials, session cookies, pairing codes, private keys, or
production addresses into the report; use placeholders.

### What to expect

- We aim to acknowledge a report within **3 business days**. This is best effort
  from a single maintainer, not a contractual SLA.
- We will confirm the impact, agree on a fix and a disclosure timeline with you
  in the private advisory, and credit you if you want credit.
- Please give us a reasonable window to release a fix before any public
  disclosure. We will coordinate the advisory and release notes with you.
- There is no PGP key for this project. GitHub private advisories are the only
  supported confidential channel.

## In scope

- Authentication, session, access/refresh token, and device pairing weaknesses.
- Cross-user or cross-host data access, including realtime channel isolation.
- Path traversal, arbitrary file read/write, symlink escape, or escape from a
  Connector workspace root or agent home.
- Command injection, argument smuggling, or agent/process escape through the
  Connector.
- SSRF and trust-boundary mistakes in reverse-proxy or trusted-header handling
  and in the Google sign-in flow.
- Trust-boundary mistakes in the desktop and Android shells: Tauri capability
  scoping, the `open_external` app command and the remote
  `opener:allow-open-url`/`open_url` grant, the Android PKCE deep-link hand-off,
  and the native download bridge.
- Attachment validation, content-type confusion, and signed-URL or asset access
  issues.
- Dependency and supply-chain issues in this repository, including the vendored
  web client, the vendored Google auth plugin, and the release artifacts.

## Out of scope

- Vulnerabilities in third-party agent harnesses (Codex, Claude, DeepSeek
  Harness, ACP) that do not involve Waystation code; report those upstream.
- Issues that require an already-compromised host, root/administrator access, or
  physical access to the machine.
- Misconfiguration of your own deployment (open registration, missing TLS,
  permissive proxy headers) that the documentation already warns about, unless
  the documentation is wrong or the code fails to defend itself.
- Best-practice or hardening suggestions with no concrete impact; open a normal
  issue or discussion instead.

## Expectations you can hold us to

- Refresh tokens and Connector tokens are stored hashed server-side; access
  tokens are short-lived signed JWTs; auth cookies are `HttpOnly` and scoped.
- File access is constrained to Connector workspace roots and agent homes.
- Local commands are executed with argument arrays, never shell string
  concatenation.
- The server-served web client's Tauri capability contains `core:default`,
  `notification:default`, and `opener:allow-open-url` scoped to `http://*` and
  `https://*`; its external links use the opener plugin's `open_url` command,
  not the local `open_external` app command. Native shells must ship this remote
  capability and the opener plugin.
- Dependencies are pinned and lockfiles are committed; release artifacts are
  built in CI from the release commit.
- Security-relevant behavior is documented in [docs/security.md](docs/security.md)
  and [docs/operations.md](docs/operations.md).

## Disclosure

We publish fixed versions and advisories; we do not list unfixed issues. If you
disagree with our assessment, we will explain the reasoning in the private
advisory and, where useful, publish a hardening note without exploit details.
