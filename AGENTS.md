# Agents Waystation contributor instructions

- For every feature change or behavior fix, update the relevant functional architecture entry in
  [project state](docs/architecture.md#current-feature-map) and record what changed and why in [Change Log](docs/CHANGELOG.md)
  in the same change. Update the English and Simplified Chinese versions together. Keep the current
  state accurate, including limitations; put the chronology and superseded behavior in the Change
  Log. Release notes under `docs/releases/` serve distribution.
- For embedded DSH Web upgrades, follow the [feature checklist](docs/DSH_WEB_UPGRADE_CHECKLIST.md).
  Review the actual build, Web browser, and native-shell behavior that the upgrade touches; a
  successful bundle build alone is insufficient. Report unchecked items explicitly.
- Use [CONTRIBUTING.md](CONTRIBUTING.md) for the build, test, and review process.
