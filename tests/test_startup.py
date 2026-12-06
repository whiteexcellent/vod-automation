"""Offline logon registration tests: fake registry, fake processes, temp files.

No test imports real winreg, installs a startup entry, starts the application,
or reads/writes an existing application's configuration or database.
"""

import contextlib
import json
import os
from pathlib import Path
import subprocess
import tempfile
import unittest
from unittest.mock import Mock, patch

from vod import startup


class FakeKey:
    def __enter__(self):
        return self

    def __exit__(self, *args):
        pass


class FakeRegistry:
    HKEY_CURRENT_USER = 100
    KEY_QUERY_VALUE = 1
    KEY_SET_VALUE = 2
    KEY_WOW64_64KEY = 256
    REG_SZ = 1
    REG_EXPAND_SZ = 2

    def __init__(self):
        self.values = {}
        self.calls = []
        self.exists = True
        self.after_set = self.after_delete = self.on_query = None
        self.key = FakeKey()

    def _open(self, method, hive, path, reserved, access):
        assert hive == self.HKEY_CURRENT_USER and path == startup.RUN_KEY and reserved == 0
        assert access in (self.KEY_QUERY_VALUE | self.KEY_WOW64_64KEY,
                          self.KEY_QUERY_VALUE | self.KEY_SET_VALUE | self.KEY_WOW64_64KEY)
        self.calls.append((method, path, access))

    def OpenKey(self, hive, path, reserved, access):
        self._open("open", hive, path, reserved, access)
        if not self.exists:
            raise FileNotFoundError
        return self.key

    def CreateKeyEx(self, hive, path, reserved, access):
        self._open("create", hive, path, reserved, access)
        self.exists = True
        return self.key

    def QueryValueEx(self, key, name):
        assert key is self.key
        self.calls.append(("query", name))
        if self.on_query:
            self.on_query(self, name)
        if name not in self.values:
            raise FileNotFoundError
        return self.values[name]

    def SetValueEx(self, key, name, reserved, kind, value):
        assert key is self.key and reserved == 0
        self.calls.append(("set", name, kind, value))
        self.values[name] = (value, kind)
        if self.after_set:
            self.after_set(self, name)

    def DeleteValue(self, key, name):
        assert key is self.key
        self.calls.append(("delete", name))
        if name not in self.values:
            raise FileNotFoundError
        del self.values[name]
        if self.after_delete:
            self.after_delete(self, name)


class StartupTests(unittest.TestCase):
    def setUp(self):
        self.temp = tempfile.TemporaryDirectory(prefix="vs-")
        self.addCleanup(self.temp.cleanup)
        # Windows TEMP can contain a DOS 8.3 alias. Plans use canonical paths.
        self.root = Path(self.temp.name).resolve()
        self.fixture(self.root)
        self.config = self.root / "config.json"
        self.reg = FakeRegistry()
        self.platform_patch = patch.object(startup, "_is_windows", return_value=True)
        self.platform_patch.start()
        self.addCleanup(self.platform_patch.stop)
        self.registry_patch = patch.object(startup, "_registry", return_value=self.reg)
        self.registry_patch.start()
        self.addCleanup(self.registry_patch.stop)
        self.popen = patch.object(startup.subprocess, "Popen", side_effect=AssertionError("Real process launch forbidden"))
        self.popen.start()
        self.addCleanup(self.popen.stop)

    def fixture(self, root):
        for name in (".venv/Scripts/python.exe", ".venv/Scripts/pythonw.exe",
                     "tools/startup_runner.py", "vod/app.py"):
            file = root / name
            file.parent.mkdir(parents=True, exist_ok=True)
            file.write_text("offline placeholder", encoding="utf-8")
        (root / "config.json").write_text(json.dumps({"automation_paused": True, "dry_run": True}), encoding="utf-8")

    def plan(self):
        return startup.plan(self.config, self.root)

    def status(self):
        return startup.status(self.config, self.root)

    def install(self):
        return startup.install(self.config, self.root)

    def remove(self):
        return startup.remove(self.config, self.root)

    def owned(self):
        current = self.plan()
        self.reg.values[current["value_name"]] = (current["command"], self.reg.REG_SZ)
        return current

    def mutations(self):
        return [call for call in self.reg.calls if call[0] in ("set", "delete")]

    def test_plan_has_exact_existing_venv_config_cwd_and_no_side_effects(self):
        before = set(self.root.rglob("*"))
        current = self.plan()
        self.assertTrue(current["ready"])
        self.assertEqual(current["launch_argv"], [str(self.root / ".venv/Scripts/pythonw.exe"),
                         str(self.root / "tools/startup_runner.py"), "--config", str(self.config)])
        self.assertEqual(current["app_argv"], [str(self.root / ".venv/Scripts/python.exe"), "-u", "-m", "vod.app",
                                              "--config", str(self.config), "serve"])
        self.assertEqual(current["working_directory"], str(self.root))
        for field in ("starts_immediately", "changes_pause", "changes_dry_run", "boot_before_logon", "requires_admin", "requires_password"):
            self.assertFalse(current[field])
        self.assertEqual(set(self.root.rglob("*")), before)
        self.assertEqual(self.reg.calls, [])

    def test_default_config_and_explicit_relative_config_follow_cli_semantics(self):
        with patch.object(startup, "ROOT", self.root):
            self.assertEqual(startup.plan()["config_path"], str(self.config))
        # The CI checkout and TEMP may be on different Windows drives. Use a
        # caller directory on the fixture's drive, distinct from project_root.
        with contextlib.chdir(self.root.parent):
            current = startup.plan(os.path.relpath(self.config), self.root)
        self.assertEqual(current["config_path"], str(self.config))

    def test_identity_is_stable_and_different_configs_are_separate(self):
        second = self.root / "sample.json"
        second.write_text("{}", encoding="utf-8")
        first = self.plan()
        again = self.plan()
        different = startup.plan(second, self.root)
        self.assertEqual(first["identity"], again["identity"])
        self.assertNotEqual(first["value_name"], different["value_name"])
        self.assertNotEqual(first["log_dir"], different["log_dir"])

    def test_spaces_unicode_and_metacharacters_use_windows_argument_quoting(self):
        # Exercise quoting without extending an already long TEMP path past
        # the real 260-unit Run limit, which has separate rejection tests.
        with tempfile.TemporaryDirectory(prefix="Ö &", dir=self.root.parent) as name:
            root = Path(name).resolve()
            self.fixture(root)
            current = startup.plan(root / "config.json", root)
            self.assertTrue(current["ready"], current["issues"])
            self.assertEqual(current["command"], subprocess.list2cmdline(current["launch_argv"]))
            self.assertTrue(current["command"].startswith('"'))
            self.assertNotIn("cmd.exe", current["command"])
            self.assertNotIn("powershell", current["command"])

    def test_injected_control_quote_percent_and_unc_paths_are_rejected(self):
        for value in ('x" & other.exe', "x\nother", "x\x00other", "%TEMP%/config.json",
                      r"\\server\share\config.json", "//server/share/config.json"):
            with self.subTest(value=value), self.assertRaises(startup.StartupError):
                startup.plan(value, self.root)
        self.assertEqual(self.mutations(), [])

    def test_missing_pythonw_and_config_fail_plan_and_install(self):
        (self.root / ".venv/Scripts/pythonw.exe").unlink()
        self.config.unlink()
        current = self.plan()
        self.assertFalse(current["ready"])
        self.assertFalse(current["checks"]["pythonw"])
        self.assertFalse(current["checks"]["config"])
        with self.assertRaises(startup.StartupError):
            self.install()
        self.assertEqual(self.reg.calls, [])
        self.assertFalse((self.root / "data").exists())

    def test_overlong_windows_command_fails_before_any_registry_write(self):
        root = self.root / ("long" * 30)
        self.fixture(root)
        current = startup.plan(root / "config.json", root)
        self.assertGreater(current["command_length"], 260)
        self.assertFalse(current["ready"])
        with self.assertRaises(startup.StartupError):
            startup.install(root / "config.json", root)
        self.assertEqual(self.reg.calls, [])

    def test_command_limit_counts_windows_utf16_units(self):
        root = self.root / ("\U0001f600" * 30)
        self.fixture(root)
        current = startup.plan(root / "config.json", root)
        self.assertEqual(current["command_length"], len(current["command"].encode("utf-16-le")) // 2)
        self.assertGreater(current["command_length"], len(current["command"]))
        self.assertFalse(current["ready"])

    def test_status_does_not_create_run_key_files_or_import_windows_on_linux(self):
        self.reg.exists = False
        before = set(self.root.rglob("*"))
        self.assertEqual(self.status()["state"], "not_installed")
        self.assertFalse(self.reg.exists)
        self.assertFalse(any(call[0] == "create" for call in self.reg.calls))
        self.assertEqual(set(self.root.rglob("*")), before)
        with patch.object(startup, "_is_windows", return_value=False), patch.object(startup, "_registry") as registry:
            self.assertEqual(self.status()["state"], "unsupported")
            registry.assert_not_called()
            with self.assertRaises(startup.StartupError):
                self.install()
            with self.assertRaises(startup.StartupError):
                self.remove()
        self.assertEqual(self.mutations(), [])

    def test_status_reads_only_our_value_and_reports_enablement_unknown(self):
        current = self.owned()
        self.reg.values["Other app"] = ("PRIVATE_TOKEN", self.reg.REG_SZ)
        result = self.status()
        self.assertTrue(result["registered"])
        self.assertIsNone(result["enabled"])
        self.assertNotIn("PRIVATE_TOKEN", json.dumps(result))
        names = [call[1] for call in self.reg.calls if call[0] == "query"]
        self.assertEqual(names, [current["value_name"]])
        self.assertEqual(self.mutations(), [])

    def test_registry_read_error_is_clear_without_exposing_raw_exception(self):
        with patch.object(self.reg, "OpenKey", side_effect=PermissionError("PRIVATE_TOKEN")):
            result = self.status()
            self.assertEqual(result["state"], "unavailable")
            self.assertNotIn("PRIVATE_TOKEN", json.dumps(result))

    def test_install_is_idempotent_preserves_settings_other_values_and_never_runs(self):
        original = self.config.read_bytes()
        self.reg.values["Other app"] = ("untouched", self.reg.REG_SZ)
        first = self.install()
        second = self.install()
        self.assertTrue(first["changed"])
        self.assertFalse(second["changed"])
        self.assertEqual([call[0] for call in self.mutations()], ["set"])
        self.assertEqual(self.config.read_bytes(), original)
        self.assertEqual(self.reg.values["Other app"], ("untouched", self.reg.REG_SZ))
        self.assertFalse((self.root / "data/queue.sqlite").exists())

    def test_install_creates_missing_run_container_only_when_requested(self):
        self.reg.exists = False
        self.assertTrue(self.install()["registered"])
        self.assertTrue(self.reg.exists)
        self.assertEqual(len(self.mutations()), 1)

    def test_conflicting_command_or_type_is_never_overwritten_or_deleted(self):
        current = self.plan()
        for value in (("unrelated private command", self.reg.REG_SZ),
                      (current["command"], self.reg.REG_EXPAND_SZ)):
            with self.subTest(value=value):
                self.reg.values[current["value_name"]] = value
                self.assertEqual(self.status()["state"], "conflict")
                for operation in (self.install, self.remove):
                    with self.assertRaises(startup.StartupError) as caught:
                        operation()
                    self.assertEqual(caught.exception.code, "conflict")
                self.assertEqual(self.reg.values[current["value_name"]], value)
        self.assertEqual(self.mutations(), [])
        self.assertFalse((self.root / "data").exists())

    def test_concurrent_conflict_before_install_is_not_overwritten(self):
        current = self.plan()
        counts = {"reads": 0}
        def change(reg, name):
            counts["reads"] += 1
            if counts["reads"] == 2:
                reg.values[name] = ("someone else", reg.REG_SZ)
        self.reg.on_query = change
        with self.assertRaises(startup.StartupError) as caught:
            self.install()
        self.assertEqual(caught.exception.code, "conflict")
        self.assertEqual(self.reg.values[current["value_name"]][0], "someone else")
        self.assertEqual(self.mutations(), [])

    def test_install_verifies_after_write_without_clobbering_a_later_change(self):
        def change(reg, name):
            reg.values[name] = ("later foreign command", reg.REG_SZ)
        self.reg.after_set = change
        with self.assertRaises(startup.StartupError) as caught:
            self.install()
        self.assertEqual(caught.exception.code, "changed")
        self.assertEqual(len(self.mutations()), 1)
        self.assertEqual(self.reg.values[self.plan()["value_name"]][0], "later foreign command")

    def test_remove_is_idempotent_and_does_not_require_deleted_executable(self):
        current = self.owned()
        self.reg.values["Other app"] = ("untouched", self.reg.REG_SZ)
        (self.root / ".venv/Scripts/pythonw.exe").unlink()
        first = self.remove()
        second = self.remove()
        self.assertTrue(first["changed"])
        self.assertFalse(second["changed"])
        self.assertNotIn(current["value_name"], self.reg.values)
        self.assertEqual(self.reg.values["Other app"], ("untouched", self.reg.REG_SZ))
        self.assertEqual([call[0] for call in self.mutations()], ["delete"])
        self.assertTrue(self.reg.exists)

    def test_concurrent_change_before_remove_is_not_deleted(self):
        current = self.owned()
        count = {"reads": 0}
        def change(reg, name):
            count["reads"] += 1
            if count["reads"] == 2:
                reg.values[name] = ("new foreign command", reg.REG_SZ)
        self.reg.on_query = change
        with self.assertRaises(startup.StartupError) as caught:
            self.remove()
        self.assertEqual(caught.exception.code, "conflict")
        self.assertEqual(self.reg.values[current["value_name"]][0], "new foreign command")
        self.assertEqual(self.mutations(), [])

    def test_remove_verifies_after_delete_without_deleting_later_value(self):
        current = self.owned()
        def replace(reg, name):
            reg.values[name] = ("new foreign command", reg.REG_SZ)
        self.reg.after_delete = replace
        with self.assertRaises(startup.StartupError) as caught:
            self.remove()
        self.assertEqual(caught.exception.code, "changed")
        self.assertEqual(self.reg.values[current["value_name"]][0], "new foreign command")
        self.assertEqual(len(self.mutations()), 1)

    def test_absent_remove_does_not_create_files_or_key(self):
        self.reg.exists = False
        self.assertFalse(self.remove()["changed"])
        self.assertFalse(self.reg.exists)
        self.assertFalse((self.root / "data").exists())
        self.assertEqual(self.mutations(), [])

    def _link_or_skip(self, source, dest, directory=False):
        try:
            dest.symlink_to(source, target_is_directory=directory)
        except OSError:
            self.skipTest("This Windows user cannot create test symlinks")

    def test_install_refuses_log_directory_link_before_mutating_registry(self):
        outside = self.root / "outside"
        outside.mkdir()
        self._link_or_skip(outside, self.root / "data", directory=True)
        with self.assertRaises(startup.StartupError):
            self.install()
        self.assertEqual(list(outside.iterdir()), [])
        self.assertEqual(self.mutations(), [])

    def test_lock_file_link_is_rejected_without_touching_target(self):
        current = self.plan()
        folder = startup._safe_log_dir(current)
        outside = self.root / "outside.txt"
        outside.write_text("unchanged", encoding="utf-8")
        self._link_or_skip(outside, folder / "registration.lock")
        with self.assertRaises(startup.StartupError):
            self.install()
        self.assertEqual(outside.read_text(encoding="utf-8"), "unchanged")
        self.assertEqual(self.mutations(), [])

    def test_log_file_and_backup_links_are_rejected(self):
        current = self.plan()
        folder = startup._safe_log_dir(current)
        outside = self.root / "outside.txt"
        outside.write_text("unchanged", encoding="utf-8")
        for name in ("startup.log", "startup.log.1", "startup.log.3"):
            target = folder / name
            self._link_or_skip(outside, target)
            with self.subTest(name=name), self.assertRaises(startup.StartupError):
                startup._logger(current)
            target.unlink()
        self.assertEqual(outside.read_text(encoding="utf-8"), "unchanged")

    def test_hardlinked_log_or_lock_file_is_rejected(self):
        current = self.plan()
        folder = startup._safe_log_dir(current)
        outside = self.root / "outside.txt"
        outside.write_text("unchanged", encoding="utf-8")
        try:
            os.link(outside, folder / "registration.lock")
        except OSError:
            self.skipTest("Filesystem cannot create hard links")
        with self.assertRaises(startup.StartupError):
            self.install()
        self.assertEqual(outside.read_text(encoding="utf-8"), "unchanged")
        self.assertEqual(self.mutations(), [])

    def test_management_lock_is_exclusive_and_released(self):
        current = self.plan()
        with startup._file_lock(current, "registration.lock"):
            with self.assertRaises(startup.StartupError) as caught:
                self.install()
            self.assertEqual(caught.exception.code, "busy")
        self.assertTrue(self.install()["registered"])

    def test_rotating_logs_have_bounded_files_and_keep_recent_output(self):
        current = self.plan()
        with patch.object(startup, "LOG_BYTES", 512):
            logger, handler = startup._logger(current)
            try:
                for index in range(100):
                    logger.info("line %03d %s", index, "x" * 100)
            finally:
                logger.removeHandler(handler)
                handler.close()
        files = sorted(Path(current["log_dir"]).glob("startup.log*"))
        self.assertEqual(len(files), 4)
        self.assertTrue(all(file.stat().st_size < 512 for file in files))
        self.assertIn("line 099", (Path(current["log_dir"]) / "startup.log").read_text(encoding="utf-8"))

    def test_runner_uses_hidden_exact_argv_with_no_shell_and_bounded_reads(self):
        current = self.plan()
        process = Mock()
        stream = Mock()
        stream.__enter__ = Mock(return_value=stream)
        stream.__exit__ = Mock(return_value=None)
        stream.read1 = Mock(side_effect=[b"hello\n", b""])
        process.stdout = stream
        process.wait.return_value = 0
        with patch.dict(os.environ, {"PYTHONPATH": "existing-bootstrap", "PYTHONHOME": "wrong-interpreter",
                                     "PYTHONSAFEPATH": "1", "VOD_FIXTURE": "preserved"}), \
                patch.object(startup.subprocess, "Popen", return_value=process) as popen:
            self.assertEqual(startup._run_child(current, Mock()), 0)
        args, kwargs = popen.call_args
        self.assertEqual(args[0], current["app_argv"])
        self.assertFalse(kwargs["shell"])
        self.assertEqual(kwargs["cwd"], str(self.root))
        self.assertEqual(kwargs["creationflags"], 0x08000000)
        self.assertEqual(kwargs["stdin"], subprocess.DEVNULL)
        self.assertEqual(kwargs["stderr"], subprocess.STDOUT)
        self.assertEqual(kwargs["env"]["PYTHONPATH"], str(self.root) + os.pathsep + "existing-bootstrap")
        self.assertNotIn("PYTHONHOME", kwargs["env"])
        self.assertEqual(kwargs["env"]["VOD_FIXTURE"], "preserved")
        self.assertEqual(stream.read1.call_args_list[0].args, (8192,))

    def test_supervisor_does_not_restart_clean_or_intentional_stops(self):
        current = self.owned()
        for code in (0, 2, 130, 143, 0xC000013A, -1073741510, -15):
            with self.subTest(code=code), patch.object(startup, "_run_child", return_value=code) as child:
                stop = Mock()
                stop.is_set.return_value = False
                self.assertEqual(startup.supervise(current, Mock(), stop), code)
                child.assert_called_once()
                stop.wait.assert_not_called()

    def test_child_output_decodes_utf8_split_across_read_boundaries(self):
        current = self.plan()
        process = Mock()
        stream = Mock()
        stream.__enter__ = Mock(return_value=stream)
        stream.__exit__ = Mock(return_value=None)
        stream.read1 = Mock(side_effect=[b"\xc3", b"\x96rnek\n", b""])
        process.stdout = stream
        process.wait.return_value = 0
        logger = Mock()
        with patch.object(startup.subprocess, "Popen", return_value=process):
            self.assertEqual(startup._run_child(current, logger), 0)
        logger.info.assert_called_once_with("%s", "Örnek")

    def test_supervisor_retries_crashes_only_three_times_with_backoff(self):
        current = self.owned()
        stop = Mock()
        stop.is_set.return_value = stop.wait.return_value = False
        with patch.object(startup, "_run_child", return_value=1) as child:
            self.assertEqual(startup.supervise(current, Mock(), stop), 1)
        self.assertEqual(child.call_count, 4)
        self.assertEqual([call.args[0] for call in stop.wait.call_args_list], [10, 30, 60])

    def test_supervisor_cancels_backoff_and_does_not_start_again(self):
        current = self.owned()
        stop = Mock()
        stop.is_set.return_value = False
        stop.wait.return_value = True
        with patch.object(startup, "_run_child", return_value=1) as child:
            self.assertEqual(startup.supervise(current, Mock(), stop), 0)
        child.assert_called_once()

    def test_removing_registration_stops_future_crash_retries(self):
        current = self.owned()
        stop = Mock()
        stop.is_set.return_value = stop.wait.return_value = False
        def child(*args):
            del self.reg.values[current["value_name"]]
            return 1
        with patch.object(startup, "_run_child", side_effect=child) as launch:
            self.assertEqual(startup.supervise(current, Mock(), stop), 2)
        launch.assert_called_once()

    def test_process_launch_failure_does_not_retry(self):
        current = self.owned()
        stop = Mock()
        stop.is_set.return_value = False
        with patch.object(startup, "_run_child", side_effect=OSError("missing")) as child:
            self.assertEqual(startup.supervise(current, Mock(), stop), 2)
        child.assert_called_once()
        stop.wait.assert_not_called()

    def test_runner_refuses_unregistered_entry_and_malformed_config_without_launch(self):
        with patch.object(startup, "_run_child") as child:
            with self.assertRaises(startup.StartupError):
                startup.run(self.config, self.root)
            self.assertFalse((self.root / "data").exists())
            self.owned()
            self.config.write_text("not JSON", encoding="utf-8")
            self.assertEqual(startup.run(self.config, self.root), 2)
            child.assert_not_called()

    def test_registered_runner_preserves_pause_dry_run_and_never_opens_database(self):
        self.owned()
        before = self.config.read_bytes()
        with patch.object(startup, "_run_child", return_value=0) as child, \
                patch("vod.db.DB", side_effect=AssertionError("DB must not be opened by launcher")):
            self.assertEqual(startup.run(self.config, self.root), 0)
        child.assert_called_once()
        self.assertEqual(before, self.config.read_bytes())
        self.assertFalse((self.root / "data/queue.sqlite").exists())


if __name__ == "__main__":
    unittest.main()
