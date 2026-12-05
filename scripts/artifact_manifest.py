#!/usr/bin/env python3
"""Generate artifact-manifest.json and SHA256SUMS for release artifacts.

Usage::

    python3 scripts/artifact_manifest.py \\
      --version 0.1.1 --component desktop --os windows --arch x64 \\
      --git-sha "$GITHUB_SHA" --out-dir dist/bundle \\
      dist/bundle

Every input path must resolve inside ``--out-dir``. Both generated files use
POSIX paths relative to that directory, so a downloaded artifact root can be
verified with ``sha256sum -c SHA256SUMS`` after extraction.

The manifest deliberately records only verifiable facts: schema, version,
component, gitSha, builtAt (UTC), target os/arch and the per-file name, path,
size, sha256 and kind (normalized extension). Signing status and toolchain
versions belong to a later release-gate change.

This script only uses the Python standard library.
"""

from __future__ import annotations

import argparse
import hashlib
import json
import os
import sys
from datetime import datetime, timezone
from pathlib import Path
from typing import Iterable, Sequence

SCHEMA = "waystation.artifact-manifest/v1"
MANIFEST_NAME = "artifact-manifest.json"
CHECKSUMS_NAME = "SHA256SUMS"
CHUNK_SIZE = 1024 * 1024


class ManifestError(Exception):
    """Raised when an input cannot be represented in a trustworthy manifest."""


def _sha256(path: Path) -> str:
    digest = hashlib.sha256()
    with path.open("rb") as handle:
        for chunk in iter(lambda: handle.read(CHUNK_SIZE), b""):
            digest.update(chunk)
    return digest.hexdigest()


def _kind(path: Path) -> str:
    """Return a stable artifact kind from the file extension."""
    suffix = path.suffix.lower().lstrip(".")
    return suffix or "file"


def _iter_files(directory: Path) -> Iterable[Path]:
    for root, dirnames, filenames in os.walk(directory, followlinks=False):
        dirnames.sort()
        for filename in sorted(filenames):
            yield Path(root) / filename


def _relative(path: Path, out_dir: Path) -> str:
    try:
        rel = os.path.relpath(path, out_dir)
    except ValueError as exc:  # Windows paths on different drives.
        raise ManifestError(
            f"artifact path escapes output directory: {path}"
        ) from exc
    if rel == os.pardir or rel.startswith(os.pardir + os.sep) or os.path.isabs(rel):
        raise ManifestError(f"artifact path escapes output directory: {path}")
    return rel.replace(os.sep, "/")


def _collect_files(inputs: Sequence[str], out_dir: Path) -> list[tuple[Path, str]]:
    """Collect regular files under out_dir, sorted by relative POSIX path."""
    out_resolved = out_dir.resolve()
    generated = {
        (out_dir / MANIFEST_NAME).resolve(),
        (out_dir / CHECKSUMS_NAME).resolve(),
    }
    generated_lexical = {out_dir / MANIFEST_NAME, out_dir / CHECKSUMS_NAME}
    found: dict[Path, str] = {}

    for raw in inputs:
        candidate = Path(os.path.abspath(raw))
        if candidate.is_symlink() and not candidate.exists():
            raise ManifestError(f"input is a broken symlink: {raw}")
        if not candidate.exists():
            raise ManifestError(f"input does not exist: {raw}")
        if candidate.is_dir():
            paths: Iterable[Path] = _iter_files(candidate)
        elif candidate.is_file():
            paths = (candidate,)
        else:
            raise ManifestError(f"input is not a regular file or directory: {raw}")

        for path in paths:
            lexical = Path(os.path.abspath(path))
            if lexical in generated_lexical:
                continue
            try:
                resolved = lexical.resolve()
            except (OSError, RuntimeError) as exc:
                raise ManifestError(f"cannot resolve artifact path: {lexical}") from exc
            if resolved in generated:
                continue
            if not resolved.is_relative_to(out_resolved):
                raise ManifestError(
                    f"artifact path escapes output directory: {lexical} "
                    f"(resolves to {resolved})"
                )
            rel = _relative(lexical, out_dir)
            if not resolved.is_file():
                raise ManifestError(
                    f"artifact is not a regular file (broken symlink?): {lexical}"
                )
            found.setdefault(lexical, rel)

    return sorted(found.items(), key=lambda item: item[1])


def _checksum_line(digest: str, rel_path: str) -> str:
    """Format one GNU sha256sum line, escaping backslashes/newlines when needed."""
    if any(char in rel_path for char in ("\\", "\n", "\r")):
        escaped = (
            rel_path.replace("\\", "\\\\")
            .replace("\n", "\\n")
            .replace("\r", "\\r")
        )
        return f"\\{digest}  {escaped}\n"
    return f"{digest}  {rel_path}\n"


def _utc_now() -> str:
    return datetime.now(timezone.utc).strftime("%Y-%m-%dT%H:%M:%SZ")


def _write_text(path: Path, text: str) -> None:
    with path.open("w", encoding="utf-8", newline="\n") as handle:
        handle.write(text)


def generate_manifest(
    inputs: Sequence[str],
    out_dir: str,
    *,
    version: str,
    component: str,
    target_os: str,
    arch: str,
    git_sha: str,
) -> tuple[Path, Path, int]:
    """Write the manifest and checksums, returning their paths and file count."""
    values = {
        "version": version,
        "component": component,
        "os": target_os,
        "arch": arch,
        "git-sha": git_sha,
    }
    for label, value in values.items():
        if not value or not value.strip():
            raise ManifestError(f"--{label} must not be empty")
    version = version.strip()
    component = component.strip()
    target_os = target_os.strip()
    arch = arch.strip()
    git_sha = git_sha.strip()

    out_path = Path(os.path.abspath(out_dir))
    if out_path.exists() and not out_path.is_dir():
        raise ManifestError(f"output directory is not a directory: {out_path}")
    out_path.mkdir(parents=True, exist_ok=True)

    files = _collect_files(inputs, out_path)
    if not files:
        raise ManifestError("no artifact files found in the given input paths")

    entries: list[dict[str, object]] = []
    checksum_lines: list[str] = []
    for path, rel_path in files:
        try:
            digest = _sha256(path)
            size = path.stat().st_size
        except OSError as exc:
            raise ManifestError(f"cannot hash {rel_path}: {exc}") from exc
        entries.append(
            {
                "name": Path(rel_path).name,
                "path": rel_path,
                "size": size,
                "sha256": digest,
                "os": target_os,
                "arch": arch,
                "kind": _kind(Path(rel_path)),
            }
        )
        checksum_lines.append(_checksum_line(digest, rel_path))

    manifest = {
        "schema": SCHEMA,
        "component": component,
        "version": version,
        "gitSha": git_sha,
        "builtAt": _utc_now(),
        "os": target_os,
        "arch": arch,
        "artifacts": entries,
    }

    manifest_path = out_path / MANIFEST_NAME
    checksums_path = out_path / CHECKSUMS_NAME
    _write_text(manifest_path, json.dumps(manifest, indent=2, ensure_ascii=False) + "\n")
    _write_text(checksums_path, "".join(checksum_lines))
    return manifest_path, checksums_path, len(entries)


def build_parser() -> argparse.ArgumentParser:
    parser = argparse.ArgumentParser(
        description=(
            "Generate artifact-manifest.json and SHA256SUMS for files under "
            "the output directory."
        )
    )
    parser.add_argument(
        "inputs",
        nargs="+",
        metavar="PATH",
        help="file or directory to include; directories are walked recursively",
    )
    parser.add_argument("--version", required=True, help="application version")
    parser.add_argument("--component", required=True, help="component name")
    parser.add_argument("--os", dest="target_os", required=True, help="target OS")
    parser.add_argument("--arch", required=True, help="target architecture")
    parser.add_argument("--git-sha", required=True, help="commit SHA")
    parser.add_argument(
        "--out-dir",
        required=True,
        help="directory that contains every input and receives the generated files",
    )
    return parser


def main(argv: Sequence[str] | None = None) -> int:
    args = build_parser().parse_args(argv)
    try:
        manifest_path, checksums_path, count = generate_manifest(
            args.inputs,
            args.out_dir,
            version=args.version,
            component=args.component,
            target_os=args.target_os,
            arch=args.arch,
            git_sha=args.git_sha,
        )
    except ManifestError as exc:
        print(f"error: {exc}", file=sys.stderr)
        return 1
    print(f"wrote {manifest_path} ({count} artifacts)")
    print(f"wrote {checksums_path}")
    return 0


if __name__ == "__main__":
    sys.exit(main())
