#!/usr/bin/env python3
"""Tests for scripts/artifact_manifest.py (standard library only)."""

from __future__ import annotations

import hashlib
import json
import re
import shutil
import subprocess
import sys
import tempfile
import unittest
from pathlib import Path

ROOT = Path(__file__).resolve().parents[1]
SCRIPT = ROOT / "scripts" / "artifact_manifest.py"
sys.path.insert(0, str(ROOT / "scripts"))

import artifact_manifest  # noqa: E402  (path set up above)

BUILT_AT = re.compile(r"^\d{4}-\d{2}-\d{2}T\d{2}:\d{2}:\d{2}Z$")


def run_cli(*args: object) -> subprocess.CompletedProcess[str]:
    return subprocess.run(
        [sys.executable, str(SCRIPT), *(str(arg) for arg in args)],
        capture_output=True,
        text=True,
        check=False,
    )


class ArtifactManifestTest(unittest.TestCase):
    def setUp(self) -> None:
        self._tmp = tempfile.TemporaryDirectory()
        self.addCleanup(self._tmp.cleanup)
        self.tmp = Path(self._tmp.name)
        self.out = self.tmp / "out"
        self.out.mkdir()

    def write(self, rel_path: str, data: bytes) -> Path:
        path = self.out / rel_path
        path.parent.mkdir(parents=True, exist_ok=True)
        path.write_bytes(data)
        return path

    def base_args(self, *inputs: object) -> list[object]:
        return [
            "--version",
            "1.2.3",
            "--component",
            "desktop",
            "--os",
            "linux",
            "--arch",
            "x64",
            "--git-sha",
            "0123456789abcdef",
            "--out-dir",
            self.out,
            *inputs,
        ]

    def read_manifest(self) -> dict[str, object]:
        text = (self.out / "artifact-manifest.json").read_text(encoding="utf-8")
        return json.loads(text)

    def test_manifest_records_hashes_sizes_and_checksums(self) -> None:
        self.write("b.bin", b"bravo")
        self.write("nested/a.txt", b"alpha")
        self.write("nested/with space.txt", b"space")
        self.write("empty.bin", b"")

        result = run_cli(*self.base_args(self.out))
        self.assertEqual(result.returncode, 0, result.stderr)

        manifest = self.read_manifest()
        self.assertEqual(manifest["schema"], artifact_manifest.SCHEMA)
        self.assertEqual(manifest["component"], "desktop")
        self.assertEqual(manifest["version"], "1.2.3")
        self.assertEqual(manifest["gitSha"], "0123456789abcdef")
        self.assertRegex(manifest["builtAt"], BUILT_AT)
        self.assertEqual(manifest["os"], "linux")
        self.assertEqual(manifest["arch"], "x64")

        artifacts = manifest["artifacts"]
        self.assertIsInstance(artifacts, list)
        paths = [artifact["path"] for artifact in artifacts]
        self.assertEqual(
            paths,
            ["b.bin", "empty.bin", "nested/a.txt", "nested/with space.txt"],
        )
        self.assertEqual(paths, sorted(paths))

        expected = {
            "b.bin": b"bravo",
            "empty.bin": b"",
            "nested/a.txt": b"alpha",
            "nested/with space.txt": b"space",
        }
        for artifact in artifacts:
            path = artifact["path"]
            data = expected[path]
            self.assertEqual(artifact["name"], Path(path).name)
            self.assertEqual(artifact["size"], len(data))
            self.assertEqual(artifact["sha256"], hashlib.sha256(data).hexdigest())
            self.assertEqual(artifact["os"], "linux")
            self.assertEqual(artifact["arch"], "x64")
            expected_kind = Path(path).suffix.lower().lstrip(".") or "file"
            self.assertEqual(artifact["kind"], expected_kind)

        checksums = (self.out / "SHA256SUMS").read_text(encoding="utf-8")
        self.assertNotIn("artifact-manifest.json", checksums)
        self.assertNotIn("SHA256SUMS", checksums)
        for artifact in artifacts:
            self.assertIn(
                f'{artifact["sha256"]}  {artifact["path"]}',
                checksums.splitlines(),
            )

        if shutil.which("sha256sum"):
            check = subprocess.run(
                ["sha256sum", "-c", "SHA256SUMS"],
                cwd=self.out,
                capture_output=True,
                text=True,
                check=False,
            )
            self.assertEqual(check.returncode, 0, check.stderr)

    def test_sorting_is_stable_and_generated_files_are_skipped(self) -> None:
        self.write("z.txt", b"z")
        self.write("a.txt", b"a")
        self.write("m/n.txt", b"m")

        first = run_cli(*self.base_args(self.out))
        self.assertEqual(first.returncode, 0, first.stderr)
        first_manifest = self.read_manifest()
        first_checksums = (self.out / "SHA256SUMS").read_text(encoding="utf-8")
        self.assertEqual(
            [artifact["path"] for artifact in first_manifest["artifacts"]],
            ["a.txt", "m/n.txt", "z.txt"],
        )

        # Reverse input order, include the output directory itself and pass
        # files twice: sorting, deduplication and self-skipping must all hold.
        second = run_cli(
            *self.base_args(
                self.out,
                self.out / "z.txt",
                self.out / "a.txt",
                self.out / "m",
            )
        )
        self.assertEqual(second.returncode, 0, second.stderr)
        second_manifest = self.read_manifest()
        self.assertEqual(second_manifest["artifacts"], first_manifest["artifacts"])
        self.assertEqual(
            (self.out / "SHA256SUMS").read_text(encoding="utf-8"),
            first_checksums,
        )
        self.assertEqual(
            [artifact["path"] for artifact in second_manifest["artifacts"]],
            ["a.txt", "m/n.txt", "z.txt"],
        )

    def test_empty_input_directory_fails(self) -> None:
        empty = self.out / "empty"
        empty.mkdir()

        result = run_cli(*self.base_args(empty))
        self.assertNotEqual(result.returncode, 0)
        self.assertIn("no artifact files found", result.stderr)
        self.assertFalse((self.out / "artifact-manifest.json").exists())
        self.assertFalse((self.out / "SHA256SUMS").exists())

    def test_missing_input_fails(self) -> None:
        missing = self.out / "missing.bin"

        result = run_cli(*self.base_args(missing))
        self.assertNotEqual(result.returncode, 0)
        self.assertIn("does not exist", result.stderr)
        self.assertFalse((self.out / "artifact-manifest.json").exists())

    def test_file_outside_output_directory_is_rejected(self) -> None:
        outside = self.tmp / "outside.bin"
        outside.write_bytes(b"outside")

        result = run_cli(*self.base_args(outside))
        self.assertNotEqual(result.returncode, 0)
        self.assertIn("escapes output directory", result.stderr)
        self.assertFalse((self.out / "artifact-manifest.json").exists())
        self.assertFalse((self.out / "SHA256SUMS").exists())

    def test_relative_path_escape_is_rejected(self) -> None:
        outside = self.tmp / "outside.bin"
        outside.write_bytes(b"outside")
        escaped = self.out / ".." / "outside.bin"

        result = run_cli(*self.base_args(escaped))
        self.assertNotEqual(result.returncode, 0)
        self.assertIn("escapes output directory", result.stderr)

    def test_symlink_escape_is_rejected(self) -> None:
        outside = self.tmp / "outside.bin"
        outside.write_bytes(b"outside")
        link = self.out / "leak.bin"
        try:
            link.symlink_to(outside)
        except (OSError, NotImplementedError):
            self.skipTest("symlinks are not available on this platform")

        result = run_cli(*self.base_args(self.out))
        self.assertNotEqual(result.returncode, 0)
        self.assertIn("escapes output directory", result.stderr)


if __name__ == "__main__":
    unittest.main()
