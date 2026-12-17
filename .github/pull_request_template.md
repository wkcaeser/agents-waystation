## Summary

<!-- One or two sentences: what changed and why. Link the issue if there is one. -->

## Changes

-

## Verification

- [ ] `make check` passes
- [ ] Unit tests added or updated for the behavior change
- [ ] Integration stack / `make e2e` run for realtime, queue, or client changes
- [ ] Manual verification (steps below)
- [ ] Not verified (OS, harness, device, credentials)

<!--
How was it verified? Include commands, and name the operating systems, shells,
and real harnesses you exercised. Say explicitly what you did not verify.
Public CI does not run Playwright; client, realtime, and queue changes should be
checked against the integration stack locally.
-->

## Risk and rollback

<!-- What can break, who is affected, and how to roll back. -->

## Docs

- [ ] Updated `docs/configuration.md`, `docs/api.md`, or `docs/architecture.md` if behavior, API, or configuration changed
- [ ] Updated `CHANGELOG.md` for user-visible changes
- [ ] Added release notes under `docs/releases/` if this is a release PR

## Checklist

- [ ] One behavior per PR; no unrelated formatting or refactors
- [ ] Commits use Conventional Commits and are signed off (`git commit -s`, DCO)
- [ ] No secrets, tokens, production addresses, or private hostnames
- [ ] No generated artifacts, build output, test reports, or screenshots of real data
