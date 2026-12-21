#!/usr/bin/env python3
"""Repository self-check; no third-party dependencies.

Checks:
1. required files exist and are non-empty;
2. retired internal documentation trees are gone;
3. relative Markdown links resolve;
4. obvious token/private-key patterns are absent.
5. remote Tauri pages may open http(s) URLs through the scoped opener command.
6. every embedded DSH Web feature has a matching upgrade check.
"""

from __future__ import annotations

import json
import re
import sys
from pathlib import Path

ROOT = Path(__file__).resolve().parents[1]

BILINGUAL_DOCS = ["README", "architecture", "DSH_WEB_FEATURES", "DSH_WEB_UPGRADE_CHECKLIST", "CHANGELOG"]

REQUIRED = [
    "README.md",
    "README.en.md",
    "AGENTS.md",
    "LICENSE",
    "CONTRIBUTING.md",
    "CODE_OF_CONDUCT.md",
    "SECURITY.md",
    "SUPPORT.md",
    "MAINTAINERS.md",
    "THIRD_PARTY_NOTICES.md",
    "Makefile",
    ".gitignore",
    ".gitattributes",
    ".editorconfig",
    ".env.example",
    "go.work",
    "package.json",
    ".tool-versions",
    ".node-version",
    "pnpm-lock.yaml",
    *(f"docs/{name}{suffix}.md" for name in BILINGUAL_DOCS for suffix in ("", ".zh-CN")),
    "docs/getting-started.md",
    "docs/configuration.md",
    "docs/api.md",
    "docs/development.md",
    "docs/operations.md",
    "docs/security.md",
    "docs/monitoring.md",
    "docs/files.md",
    "docs/queue.md",
    "docs/desktop.md",
    "docs/android.md",
    "docs/releases/v0.1.1.md",
    "version.json",
    "src/README.md",
    "scripts/check_repo.py",
    ".github/workflows/ci.yml",
    ".github/workflows/release.yml",
    ".github/workflows/codeql.yml",
    ".github/dependabot.yml",
    ".github/pull_request_template.md",
    ".github/ISSUE_TEMPLATE/feature.yml",
    ".github/ISSUE_TEMPLATE/bug.yml",
    ".github/ISSUE_TEMPLATE/config.yml",
    "src/services/server/cmd/waystation-server/main.go",
    "src/services/connector/cmd/waystation-connector/main.go",
    "src/apps/client/index.html",
    "src/apps/client/connect.html",
    "src/apps/client/sw.js",
    "src/apps/shell-desktop/src-tauri/tauri.conf.json",
    "src/apps/shell-desktop/src-tauri/Cargo.lock",
    "deploy/Dockerfile",
    "deploy/compose.yml",
    "deploy/quickstart.sh",
    "deploy/install-connector.sh",
    "deploy/install-connector.ps1",
]

SECRET_PATTERNS = [
    re.compile(r"ghp_[A-Za-z0-9]{20,}"),
    re.compile(r"github_pat_[A-Za-z0-9_]{20,}"),
    re.compile(r"sk-[A-Za-z0-9]{20,}"),
    re.compile(r"AKIA[0-9A-Z]{16}"),
    re.compile(r"xox[baprs]-[A-Za-z0-9-]{10,}"),
    re.compile(r"-----BEGIN (RSA|OPENSSH|EC|DSA) PRIVATE KEY-----"),
    re.compile(r"GOCSPX-[A-Za-z0-9_-]{10,}"),
]

FENCE = re.compile(r"^\s*(```|~~~)")
LINK = re.compile(r"\[[^\]]*\]\(([^)]+)\)")

errors: list[str] = []
warnings: list[str] = []


def err(message: str) -> None:
    errors.append(message)


def warn(message: str) -> None:
    warnings.append(message)


def check_required() -> None:
    required = REQUIRED.copy()
    try:
        version = json.loads((ROOT / "version.json").read_text(encoding="utf-8"))["version"]
        if not isinstance(version, str) or not re.fullmatch(r"\d+\.\d+\.\d+", version):
            err("version.json: expected a version in X.Y.Z form")
        else:
            notes = f"docs/releases/v{version}.md"
            if notes not in required:
                required.append(notes)
    except (OSError, ValueError, KeyError, TypeError) as error:
        err(f"could not read version.json: {error}")
    for rel in required:
        path = ROOT / rel
        if not path.is_file():
            err(f"missing required file: {rel}")
        elif path.stat().st_size == 0:
            err(f"required file is empty: {rel}")


def check_links() -> None:
    skip_dirs = {".git", "node_modules", ".venv", ".local-dev", "dist", "build", "target", "vendor"}
    for path in sorted(ROOT.rglob("*.md")):
        if skip_dirs.intersection(path.parts):
            continue
        if "reference" in path.parts:
            # Dated upstream reports keep paths from their research context.
            continue
        rel = path.relative_to(ROOT)
        in_fence = False
        for lineno, line in enumerate(path.read_text(encoding="utf-8").splitlines(), 1):
            if FENCE.match(line):
                in_fence = not in_fence
                continue
            if in_fence:
                continue
            for target in LINK.findall(line):
                target = target.strip()
                if target.startswith(("http://", "https://", "mailto:", "#", "/")):
                    continue
                if any(token in target for token in ("...", "{", "}", "$", "<", ">")):
                    continue
                local = target.split("#", 1)[0].split("?", 1)[0]
                if not local:
                    continue
                resolved = (path.parent / local).resolve()
                if not resolved.exists():
                    err(f"{rel}:{lineno}: link target does not exist: {target}")


def check_secrets() -> None:
    skip_dirs = {".git", "node_modules", ".venv", ".local-dev", "dist", "build", "vendor"}
    for path in sorted(ROOT.rglob("*")):
        if not path.is_file() or skip_dirs.intersection(path.parts):
            continue
        if path.suffix.lower() in {".png", ".jpg", ".jpeg", ".webp", ".gif", ".pdf", ".zip"}:
            continue
        try:
            text = path.read_text(encoding="utf-8")
        except (UnicodeDecodeError, OSError):
            continue
        for pattern in SECRET_PATTERNS:
            match = pattern.search(text)
            if match:
                    err(f"{path.relative_to(ROOT)}: suspected secret: {match.group(0)[:12]}...")


def check_remote_external_links() -> None:
    """The remote web client needs an explicit, http(s)-scoped opener grant."""
    capability = ROOT / "src/apps/shell-desktop/src-tauri/capabilities/remote.json"
    index = ROOT / "src/apps/client/index.html"
    try:
        data = json.loads(capability.read_text(encoding="utf-8"))
    except (OSError, json.JSONDecodeError) as error:
        err(f"could not read remote Tauri capability: {error}")
        return
    permissions = data.get("permissions", [])
    grants_opener = False
    scoped_urls: set[str] = set()
    for permission in permissions:
        if permission == "opener:allow-open-url":
            grants_opener = True
        elif isinstance(permission, dict) and permission.get("identifier") == "opener:allow-open-url":
            grants_opener = True
            for entry in permission.get("allow", []):
                if isinstance(entry, dict) and isinstance(entry.get("url"), str):
                    scoped_urls.add(entry["url"])
    if not grants_opener:
        err("remote Tauri capability must grant opener:allow-open-url for external links")
    if not {"http://*", "https://*"}.issubset(scoped_urls):
        err("remote Tauri opener permission must be scoped to http://* and https://*")
    try:
        html = index.read_text(encoding="utf-8")
    except OSError as error:
        err(f"could not read client index.html: {error}")
        return
    if "plugin:opener|open_url" not in html:
        err("web client must open external links with plugin:opener|open_url")


def check_legacy_docs() -> None:
    """Reject stale private documentation trees."""
    forbidden = [
        "docs/specs",
        "docs/plans",
        "docs/handoffs",
        "docs/decisions",
        "docs/design",
        "docs/ai",
        "docs/architecture",
        "docs/reference",
        "docs/conversation-storage-refactor.md",
        "docs/windowed-log-native-history.md",
        "docs/session-event-lifecycle.md",
        "docs/google-login-readiness.md",
        "docs/host-queue.md",
        "docs/status.md",
        "docs/roadmap.md",
        "docs/vision.md",
    ]
    for rel in forbidden:
        if (ROOT / rel).exists():
            err(f"retired internal documentation is still present: {rel}")


def check_bilingual_docs() -> None:
    docs = ROOT / "docs"
    for name in BILINGUAL_DOCS:
        en, zh = docs / f"{name}.md", docs / f"{name}.zh-CN.md"
        for lang, peer in ((en, zh), (zh, en)):
            if lang.is_file() and f"]({peer.name})" not in lang.read_text(encoding="utf-8"):
                err(f"{lang.name} is missing a language-switch link to {peer.name}")

    expected_ids = None
    for suffix in ("", ".zh-CN"):
        inventory = docs / f"DSH_WEB_FEATURES{suffix}.md"
        checklist = docs / f"DSH_WEB_UPGRADE_CHECKLIST{suffix}.md"
        if not inventory.is_file() or not checklist.is_file():
            continue  # check_required reports missing files.
        feature_ids = re.findall(r"^\| ([A-Z]+\d+) \|", inventory.read_text(encoding="utf-8"), re.MULTILINE)
        check_ids = re.findall(r"^\| \[ \] ([A-Z]+\d+) · ", checklist.read_text(encoding="utf-8"), re.MULTILINE)
        if not feature_ids or len(feature_ids) != len(set(feature_ids)) or feature_ids != check_ids:
            err(f"{inventory.name}: feature IDs must be unique and match {checklist.name} in order")
        if expected_ids is not None and feature_ids != expected_ids:
            err("DSH Web feature IDs must match between the English and Chinese inventories")
        expected_ids = feature_ids


def main() -> int:
    check_required()
    check_legacy_docs()
    check_links()
    check_secrets()
    check_remote_external_links()
    check_bilingual_docs()

    for message in warnings:
        print(f"WARN: {message}")
    for message in errors:
        print(f"ERROR: {message}")

    if errors:
        print(f"\n{len(errors)} error(s)")
        return 1

    print("OK: required files, docs links and secret scan passed")
    return 0


if __name__ == "__main__":
    sys.exit(main())
