# Maintainers

Agents Waystation is currently maintained by one person. This file describes how
the project is run so contributors know what to expect.

## Model

The project uses a single-maintainer BDFL model:

- The maintainer has final say on scope, design, releases, and repository
  access.
- Decisions are made in public: issues, pull requests, or discussions. Rationale
  is recorded where the change lands, not in a private document.
- Small, reversible changes are decided by the author and reviewed in the PR.
  Larger changes (protocol, storage, security boundaries, release tooling) need
  an issue with the problem, proposal, alternatives, and scope agreed before
  implementation.
- Security fixes may be developed privately and released before the details are
  published (see [SECURITY.md](SECURITY.md)).

## Current maintainer

| Role | GitHub |
| --- | --- |
| Maintainer (all areas, releases, security) | [@wkcaeser](https://github.com/wkcaeser) |

There are no other maintainers or organization members with write access.

## Merge policy

- Changes land via pull request. Direct pushes to `main` are disabled by branch
  protection.
- `main` requires the CI checks from `.github/workflows/ci.yml` to pass.
- Accepted PRs are squash-merged, keeping one commit per behavior and a linear
  history. The PR description is the durable record.
- Commits must carry the Developer Certificate of Origin sign-off
  (`git commit -s`).
- A PR may be asked to split if it mixes behaviors, formatting, or refactors.
- Flaky or failing CI is fixed before merge; `main` is expected to be releasable
  at all times.

## Releases

Release cadence is best effort and tied to meaningful user-visible change, not a
fixed schedule. The version source of truth is `version.json`; see
[CONTRIBUTING.md](CONTRIBUTING.md#release-process) for the mirrored manifests,
release notes, the tag-triggered release workflow, the 14-artifact release set
(12 Go binaries plus the Windows installer and Android APK), and the manual
desktop/Android workflows.

## How to become a maintainer

There is no formal application process. A contributor may be invited after a
sustained record of:

- high-quality, well-tested contributions across more than one area;
- careful reviews that catch real problems;
- sound judgment about scope, security, and backwards compatibility;
- reliable follow-through on issues they take on.

Access is granted incrementally (triage, then merge rights on specific areas,
then full write access and release duties). The maintainer will announce any
change in the repository.

## Availability and escalation

Reviews and releases are best effort; the maintainer may be unavailable for
stretches of time. For time-sensitive security reports, use the private advisory
channel in [SECURITY.md](SECURITY.md). For conduct reports, use
`conduct@example.com` (handled privately).
