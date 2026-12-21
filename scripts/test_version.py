import json
import tempfile
import unittest
from pathlib import Path

import version


class VersionCheckTests(unittest.TestCase):
    def make_tree(self, version="0.1.2", tauri=None, cargo=None, connector=None, client=None):
        root = Path(tempfile.mkdtemp())
        (root / "version.json").write_text(json.dumps({"version": version}), encoding="utf-8")
        tauri_dir = root / "src/apps/shell-desktop/src-tauri"
        tauri_dir.mkdir(parents=True)
        (tauri_dir / "tauri.conf.json").write_text(json.dumps({"version": tauri or version}), encoding="utf-8")
        (tauri_dir / "Cargo.toml").write_text(f'[package]\nname = "x"\nversion = "{cargo or version}"\n', encoding="utf-8")
        connector_dir = root / "src/services/connector/internal"
        connector_dir.mkdir(parents=True)
        (connector_dir / "version.go").write_text(
            f'package internal\n\nconst ConnectorVersion = "{connector or version}"\n', encoding="utf-8"
        )
        client_dir = root / "src/apps/client/src/aw-services"
        client_dir.mkdir(parents=True)
        (client_dir / "brand.ts").write_text(
            f"export const BRAND_VERSION = '{client or version}'\n", encoding="utf-8"
        )
        return root

    def test_matching_versions(self):
        root = self.make_tree()
        self.assertEqual(version.check(root), [])
        self.assertEqual(version.read_tauri_version(root), "0.1.2")
        self.assertEqual(version.read_cargo_version(root), "0.1.2")
        self.assertEqual(version.read_connector_version(root), "0.1.2")
        self.assertEqual(version.read_client_version(root), "0.1.2")

    def test_drift_is_reported(self):
        root = self.make_tree(tauri="0.2.0", cargo="0.3.0")
        errors = version.check(root)
        self.assertEqual(len(errors), 2)
        self.assertTrue(any("tauri.conf.json" in e for e in errors))
        self.assertTrue(any("Cargo.toml" in e for e in errors))

    def test_connector_and_client_drift_is_reported(self):
        root = self.make_tree(connector="0.1.0-dev", client="0.1.0")
        errors = version.check(root)
        self.assertEqual(len(errors), 2)
        self.assertTrue(any("version.go" in error for error in errors))
        self.assertTrue(any("aw-services/brand.ts" in error for error in errors))

    def test_empty_version_rejected(self):
        root = self.make_tree()
        (root / "version.json").write_text(json.dumps({"version": ""}), encoding="utf-8")
        with self.assertRaises(ValueError):
            version.load_version(root)


if __name__ == "__main__":
    unittest.main()
