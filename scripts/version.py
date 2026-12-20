#!/usr/bin/env python3
"""Check the single app version source against every manifest that ships it.

`version.json` is the release source of truth. Workspace JS packages may stay
at 0.0.0 (private), but the desktop shell bundle and Rust crate must match the
released version, and so must the Connector binary and the client brand badge.
Usage:

    python3 scripts/version.py --check
    python3 scripts/version.py --json
"""

from __future__ import annotations

import argparse
import json
import re
import sys
from pathlib import Path

ROOT = Path(__file__).resolve().parent.parent
VERSION_FILE = ROOT / "version.json"
TAURI_CONF = ROOT / "src/apps/shell-desktop/src-tauri/tauri.conf.json"
CARGO_TOML = ROOT / "src/apps/shell-desktop/src-tauri/Cargo.toml"
CONNECTOR_VERSION = ROOT / "src/services/connector/internal/version.go"
CLIENT_BRAND = ROOT / "src/apps/client/src/aw-services/brand.ts"


def load_version(root: Path = ROOT) -> dict:
    path = root / "version.json"
    data = json.loads(path.read_text(encoding="utf-8"))
    if not isinstance(data.get("version"), str) or not data["version"].strip():
        raise ValueError("version.json: version must be a non-empty string")
    return data


def read_tauri_version(root: Path = ROOT) -> str:
    data = json.loads((root / "src/apps/shell-desktop/src-tauri/tauri.conf.json").read_text(encoding="utf-8"))
    value = data.get("version")
    if not isinstance(value, str):
        raise ValueError("tauri.conf.json: missing version")
    return value


def read_cargo_version(root: Path = ROOT) -> str:
    text = (root / "src/apps/shell-desktop/src-tauri/Cargo.toml").read_text(encoding="utf-8")
    match = re.search(r'^version\s*=\s*"([^"]+)"\s*$', text, re.MULTILINE)
    if not match:
        raise ValueError("Cargo.toml: missing package version")
    return match.group(1)


def read_connector_version(root: Path = ROOT) -> str:
    text = (root / "src/services/connector/internal/version.go").read_text(encoding="utf-8")
    match = re.search(r'^const ConnectorVersion\s*=\s*"([^"]+)"\s*$', text, re.MULTILINE)
    if not match:
        raise ValueError("connector internal/version.go: missing ConnectorVersion")
    return match.group(1)


def read_client_version(root: Path = ROOT) -> str:
    path = root / "src/apps/client/src/aw-services/brand.ts"
    if not path.is_file():
        # Older trees kept the brand constant in the plugin entry file.
        path = root / "src/apps/client/src/aw-services.client.ts"
    text = path.read_text(encoding="utf-8")
    match = re.search(r"^(?:export\s+)?const BRAND_VERSION\s*=\s*'([^']+)'\s*$", text, re.MULTILINE)
    if not match:
        raise ValueError("client aw-services/brand.ts: missing BRAND_VERSION")
    return match.group(1)


def check(root: Path = ROOT) -> list[str]:
    source = load_version(root)["version"]
    errors: list[str] = []
    readers = [
        ("tauri.conf.json", read_tauri_version),
        ("Cargo.toml", read_cargo_version),
        ("connector internal/version.go", read_connector_version),
        ("client aw-services/brand.ts", read_client_version),
    ]
    for label, read in readers:
        value = read(root)
        if value != source:
            errors.append(f"{label} version {value!r} != version.json {source!r}")
    return errors


def main(argv: list[str] | None = None) -> int:
    parser = argparse.ArgumentParser(description=__doc__)
    group = parser.add_mutually_exclusive_group(required=True)
    group.add_argument("--check", action="store_true", help="exit non-zero on drift")
    group.add_argument("--json", action="store_true", help="print the version manifest")
    args = parser.parse_args(argv)
    if args.json:
        print(json.dumps(load_version(), ensure_ascii=False, indent=2))
        return 0
    errors = check()
    if errors:
        for error in errors:
            print(f"ERROR: {error}", file=sys.stderr)
        return 1
    print(f"version OK: {load_version()['version']}")
    return 0


if __name__ == "__main__":
    raise SystemExit(main())
