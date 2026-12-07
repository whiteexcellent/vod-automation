"""Offline tests for the Tauri 2 + Rust desktop shell and shortcut target resolution."""

import json
import tempfile
import tomllib
import unittest
from pathlib import Path

from tools import install_desktop_shortcut

ROOT = Path(__file__).resolve().parents[1]


class TauriDesktopTests(unittest.TestCase):
    def test_cargo_toml_and_tauri_conf_match_requirements(self):
        cargo = tomllib.loads((ROOT / "src-tauri" / "Cargo.toml").read_text(encoding="utf-8"))
        self.assertEqual(cargo["package"]["name"], "vod-automation-studio")
        self.assertEqual(cargo["dependencies"]["dunce"], "1")
        self.assertEqual(cargo["dependencies"]["tauri"]["version"], "2")
        self.assertIn("tray-icon", cargo["dependencies"]["tauri"]["features"])

        conf = json.loads((ROOT / "src-tauri" / "tauri.conf.json").read_text(encoding="utf-8"))
        self.assertEqual(conf["productName"], "VOD Automation Studio")
        self.assertEqual(conf["identifier"], "com.vodautomation.studio")
        for icon in ("icons/32x32.png", "icons/128x128.png", "icons/128x128@2x.png", "icons/icon.ico", "icons/icon.png"):
            self.assertIn(icon, conf["bundle"]["icon"])
            self.assertTrue((ROOT / "src-tauri" / icon).is_file())

    def test_gitignore_excludes_tauri_target_and_desktop_exe(self):
        lines = {line.strip() for line in (ROOT / ".gitignore").read_text(encoding="utf-8").splitlines() if line.strip()}
        self.assertIn("src-tauri/target/", lines)
        self.assertIn("desktop/*.exe", lines)

    def test_shortcut_target_prefers_tauri_exe_and_falls_back_to_pythonw(self):
        with tempfile.TemporaryDirectory() as td:
            root = Path(td)
            (root / ".venv" / "Scripts").mkdir(parents=True)
            (root / ".venv" / "Scripts" / "pythonw.exe").write_bytes(b"")
            target, args = install_desktop_shortcut.resolve_shortcut_target(root)
            self.assertEqual(Path(target), (root / ".venv" / "Scripts" / "pythonw.exe").resolve())
            self.assertIn("-m vod.desktop_app", args)

            (root / "desktop").mkdir()
            exe = root / "desktop" / "VOD-Automation-Studio.exe"
            exe.write_bytes(b"")
            target2, args2 = install_desktop_shortcut.resolve_shortcut_target(root)
            self.assertEqual(Path(target2), exe.resolve())
            self.assertEqual(args2, "")


if __name__ == "__main__":
    unittest.main()
