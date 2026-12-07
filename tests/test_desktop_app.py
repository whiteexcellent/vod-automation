"""Offline tests for the Windows desktop launcher and server-connection controller."""

from __future__ import annotations

import contextlib
import io
import json
import subprocess
import tempfile
import unittest
import urllib.error
from pathlib import Path
from types import SimpleNamespace
from unittest.mock import patch

from tools import install_desktop_shortcut
from vod import desktop_app, tray


class _FakeHTTPResponse:
    def __init__(self, status, payload):
        self.status = status
        self._body = json.dumps(payload).encode("utf-8")

    def getcode(self):
        return self.status

    def read(self, size=-1):
        return self._body if size < 0 else self._body[:size]

    def __enter__(self):
        return self

    def __exit__(self, *args):
        return False


class _FakeOpener:
    def __init__(self, routes):
        self.routes = routes
        self.calls = []

    def open(self, request, timeout=None):
        url = request.full_url
        headers = {k.lower(): v for k, v in request.header_items()}
        self.calls.append((url, headers, timeout))
        handler = self.routes.get(url)
        if handler is None:
            raise urllib.error.URLError("unreachable")
        outcome = handler(headers) if callable(handler) else handler
        if isinstance(outcome, Exception):
            raise outcome
        status, payload = outcome
        if status >= 400:
            raise urllib.error.HTTPError(url, status, "error", {}, io.BytesIO(b""))
        return _FakeHTTPResponse(status, payload)


class DesktopAppTests(unittest.TestCase):
    def setUp(self):
        self.temp = tempfile.TemporaryDirectory(prefix="vod-desktop-")
        self.addCleanup(self.temp.cleanup)
        self.root = Path(self.temp.name)
        self.data_dir = self.root / "data"
        self.data_dir.mkdir()
        self.secret_token = "desktop-test-admin-token-0123456789abcdef"
        (self.data_dir / "admin-token.txt").write_text(self.secret_token + "\n", encoding="ascii")
        self.cfg_path = self.root / "config.json"
        self.cfg_path.write_text(
            json.dumps({"bind": "127.0.0.1", "port": 8791, "data_dir": str(self.data_dir)}),
            encoding="utf-8",
        )

    def test_validate_server_url_accepts_loopback_and_https_and_rejects_unsafe_targets(self):
        self.assertEqual(desktop_app.validate_server_url("https://Panel.Example.COM/"), "https://panel.example.com")
        self.assertEqual(desktop_app.validate_server_url("https://panel.example.com:8443"), "https://panel.example.com:8443")
        self.assertEqual(desktop_app.validate_server_url("http://127.0.0.1:8787"), "http://127.0.0.1:8787")
        self.assertEqual(desktop_app.validate_server_url("http://localhost:8788/"), "http://localhost:8788")
        self.assertEqual(desktop_app.validate_server_url("http://[::1]:8787"), "http://[::1]:8787")

        rejected = (
            "",
            "http://panel.example.com",
            "http://192.168.1.25:8787",
            "https://user:pass@panel.example.com",
            "https://panel.example.com/#frag",
            "https://panel.example.com/?token=1",
            "https://panel.example.com/subpath",
            "ftp://panel.example.com",
            "file:///C:/Windows/System32",
            "javascript:alert(1)",
            "https://169.254.169.254",
            "https://0.0.0.0:8787",
            "https://224.0.0.1",
            "https://[fe80::1]",
            "https://[::ffff:169.254.169.254]",
            "https://[::ffff:0.0.0.0]:8787",
            "https://[::ffff:224.0.0.1]",
            "http://[::ffff:192.168.1.5]:8787",
        )
        for url in rejected:
            with self.subTest(url=url):
                with self.assertRaises(ValueError):
                    desktop_app.validate_server_url(url)

    def test_local_and_remote_target_resolution_never_leaks_local_token_to_remote(self):
        controller = desktop_app.DesktopController(self.cfg_path, project_root=self.root)
        local_target = controller.resolve_target(mode="local")
        self.assertEqual(local_target["base_url"], "http://127.0.0.1:8791")
        self.assertEqual(local_target["token"], self.secret_token)

        self.assertEqual(
            desktop_app.resolve_local_base_url({"bind": "0.0.0.0", "port": 8787}),
            "http://127.0.0.1:8787",
        )
        self.assertEqual(
            desktop_app.resolve_local_base_url({"bind": "::", "port": 8787}),
            "http://[::1]:8787",
        )

        remote_target = controller.resolve_target(mode="remote", server_url="https://vod.example.com/")
        self.assertEqual(remote_target["base_url"], "https://vod.example.com")
        self.assertEqual(remote_target["token"], "")

        opened = []
        browser_ctrl = desktop_app.DesktopController(
            self.cfg_path, project_root=self.root, browser_open=lambda url, new=2: opened.append((url, new))
        )
        self.assertEqual(browser_ctrl.open_panel("panel", mode="local"), "http://127.0.0.1:8791/")
        self.assertEqual(
            browser_ctrl.open_panel("maintenance", mode="remote", server_url="https://vod.example.com"),
            "https://vod.example.com/maintenance",
        )
        self.assertEqual(
            opened,
            [("http://127.0.0.1:8791/", 2), ("https://vod.example.com/maintenance", 2)],
        )

    def test_probe_handles_healthy_paused_unreachable_and_auth_failures_without_leaking_token(self):
        status_payload = {
            "version": "0.6.0",
            "execution_profile": "production",
            "channel_slug": "jantoo",
            "dry_run": True,
            "runtime": {"paused": True},
            "disk": {"free_gb": 12.9, "total_gb": 476.0},
            "queue": {"queued": 1, "waiting_space": 19, "completed": 4, "blocked": 0, "failed": 0},
            "warnings": ["Hazırlık modu açık."],
        }

        def guarded_status(headers):
            if headers.get("authorization") != f"Bearer {self.secret_token}":
                return (401, {"error": "Yetkisiz"})
            return (200, status_payload)

        opener = _FakeOpener({
            "http://127.0.0.1:8791/health": (200, {"ok": True}),
            "http://127.0.0.1:8791/api/status": guarded_status,
        })
        with patch.object(desktop_app.startup, "status", return_value={"state": "not_installed"}):
            controller = desktop_app.DesktopController(self.cfg_path, project_root=self.root, opener=opener)
            ok = controller.check_status(mode="local")
        self.assertTrue(ok["reachable"])
        self.assertTrue(ok["health_ok"])
        self.assertEqual(ok["auth_state"], "authenticated")
        self.assertTrue(ok["status"]["paused"])
        self.assertTrue(ok["status"]["dry_run"])
        self.assertEqual(ok["status"]["waiting_space"], 19)
        self.assertNotIn(self.secret_token, json.dumps(ok))

        remote_opener = _FakeOpener({
            "https://vod.example.com/health": (200, {"ok": True}),
            "https://vod.example.com/api/status": (403, {"error": "Forbidden"}),
        })
        unauth = desktop_app.probe_server("https://vod.example.com", token="wrong", opener=remote_opener)
        self.assertTrue(unauth["reachable"])
        self.assertTrue(unauth["health_ok"])
        self.assertEqual(unauth["auth_state"], "unauthorized")
        self.assertIsNone(unauth["status"])

        down = desktop_app.probe_server("https://offline.example.com", opener=_FakeOpener({}))
        self.assertFalse(down["reachable"])
        self.assertFalse(down["health_ok"])
        self.assertEqual(down["auth_state"], "unreachable")

        req = desktop_app.urllib.request.Request("https://vod.example.com/api/status")
        self.assertIsNone(
            desktop_app._NoRedirectHandler().redirect_request(
                req, None, 302, "Found", {}, "https://evil.example.com"
            )
        )

    def test_local_server_manager_start_and_stop_lifecycle_uses_safe_subprocess_args(self):
        venv_scripts = self.root / ".venv" / "Scripts"
        venv_scripts.mkdir(parents=True)
        fake_python = venv_scripts / "python.exe"
        fake_python.write_text("", encoding="utf-8")

        spawned = []

        class _FakeProc:
            def __init__(self, argv, **kwargs):
                self.argv = argv
                self.kwargs = kwargs
                self.pid = 4242
                self.alive = True
                self.terminated = False
                self.killed = False
                self._wait_calls = 0

            def poll(self):
                return None if self.alive else 0

            def terminate(self):
                self.terminated = True

            def wait(self, timeout=None):
                self._wait_calls += 1
                if timeout == 10 and self.kwargs.get("_force_timeout"):
                    raise subprocess.TimeoutExpired(self.argv, timeout)
                self.alive = False
                return 0

            def kill(self):
                self.killed = True
                self.alive = False

        def fake_popen(argv, **kwargs):
            proc = _FakeProc(argv, **kwargs)
            spawned.append(proc)
            return proc

        mgr = desktop_app.LocalServerManager(project_root=self.root, popen_fn=fake_popen)
        first = mgr.start(self.cfg_path)
        self.assertEqual(first, {"started": True, "already_running": False, "pid": 4242})
        self.assertTrue(mgr.is_running())
        second = mgr.start(self.cfg_path)
        self.assertEqual(second, {"started": False, "already_running": True, "pid": 4242})
        self.assertEqual(len(spawned), 1)

        proc = spawned[0]
        self.assertEqual(
            proc.argv,
            [str(fake_python), "-u", "-m", "vod.app", "--config", str(self.cfg_path.resolve()), "serve"],
        )
        self.assertFalse(proc.kwargs["shell"])
        self.assertEqual(proc.kwargs["stdin"], subprocess.DEVNULL)
        self.assertEqual(proc.kwargs["stdout"], subprocess.DEVNULL)
        self.assertEqual(proc.kwargs["stderr"], subprocess.DEVNULL)

        stopped = mgr.stop()
        self.assertEqual(stopped, {"stopped": True, "was_running": True})
        self.assertTrue(proc.terminated)
        self.assertFalse(mgr.is_running())
        self.assertEqual(mgr.stop(), {"stopped": False, "was_running": False})

    def test_check_only_cli_outputs_json_without_launching_gui(self):
        fake_status = {
            "mode": "local",
            "url": "http://127.0.0.1:8791",
            "panel_url": "http://127.0.0.1:8791/",
            "maintenance_url": "http://127.0.0.1:8791/maintenance",
            "reachable": False,
            "health_ok": False,
            "auth_state": "unreachable",
            "error": "URLError",
            "status": None,
        }
        stdout = io.StringIO()
        with patch.object(desktop_app, "DesktopApp", side_effect=AssertionError("GUI must not open")), \
                patch.object(desktop_app.DesktopController, "check_status", return_value=fake_status), \
                contextlib.redirect_stdout(stdout):
            code = desktop_app.main(["--config", str(self.cfg_path), "--check-only"])
        self.assertEqual(code, 0)
        parsed = json.loads(stdout.getvalue())
        self.assertTrue(parsed["ok"])
        self.assertEqual(parsed["url"], "http://127.0.0.1:8791")

        bad_stdout = io.StringIO()
        with contextlib.redirect_stdout(bad_stdout):
            bad_code = desktop_app.main([
                "--config", str(self.cfg_path), "--mode", "remote",
                "--server-url", "http://panel.example.com", "--check-only",
            ])
        self.assertEqual(bad_code, 2)
        self.assertFalse(json.loads(bad_stdout.getvalue())["ok"])

    def test_start_desktop_app_bat_launches_pythonw_desktop_module(self):
        bat = (Path(__file__).resolve().parents[1] / "START_DESKTOP_APP.bat").read_text(encoding="utf-8")
        self.assertIn("pythonw.exe", bat)
        self.assertIn("-m vod.desktop_app --config config.json", bat)

    def test_profile_selector_defaults_to_production_and_copies_local_token_without_exposing(self):
        self.assertEqual(
            desktop_app.default_profile_for("local", self.root / "config.json", self.root),
            desktop_app.PROFILE_PRODUCTION,
        )
        self.assertEqual(
            desktop_app.default_profile_for("local", self.root / "config.sample.json", self.root),
            desktop_app.PROFILE_SAMPLE,
        )
        self.assertEqual(
            desktop_app.default_profile_for("remote", self.root / "config.json", self.root),
            desktop_app.PROFILE_REMOTE,
        )
        self.assertEqual(
            desktop_app.profile_target(desktop_app.PROFILE_PRODUCTION, self.root),
            {"mode": "local", "config_path": str((self.root / "config.json").resolve())},
        )
        self.assertEqual(
            desktop_app.profile_target(desktop_app.PROFILE_SAMPLE, self.root),
            {"mode": "local", "config_path": str((self.root / "config.sample.json").resolve())},
        )
        self.assertEqual(
            desktop_app.profile_target(desktop_app.PROFILE_REMOTE, self.root),
            {"mode": "remote", "config_path": ""},
        )

        controller = desktop_app.DesktopController(self.cfg_path, project_root=self.root)
        self.assertEqual(controller.copy_local_admin_token(), self.secret_token)
        sample_data = self.root / "data-samples"
        sample_data.mkdir()
        (sample_data / "admin-token.txt").write_text("sample-admin-token-0123456789abcdef\n", encoding="ascii")
        sample_cfg = self.root / "config.sample.json"
        sample_cfg.write_text(json.dumps({"port": 8788, "data_dir": str(sample_data)}), encoding="utf-8")
        self.assertEqual(
            controller.copy_local_admin_token(sample_cfg),
            "sample-admin-token-0123456789abcdef",
        )
        status_json = json.dumps(controller.check_status(mode="local"))
        self.assertNotIn(self.secret_token, status_json)

    def test_tray_controller_routes_commands_and_desktop_hide_vs_quit_lifecycle(self):
        calls = []
        running = [False]
        controller = tray.TrayController(
            on_show_window=lambda: calls.append("show"),
            on_toggle_window=lambda: calls.append("toggle"),
            on_open_panel=lambda: calls.append("panel"),
            on_open_maintenance=lambda: calls.append("maintenance"),
            on_toggle_server=lambda: calls.append("server"),
            on_quit=lambda: calls.append("quit"),
            is_server_running=lambda: running[0],
            icon_path=self.root / "vod" / "assets" / "vod_studio.ico",
        )
        self.assertEqual(controller.menu_items()[3][1], "Sunucuyu Başlat")
        running[0] = True
        self.assertEqual(controller.menu_items()[3][1], "Sunucuyu Durdur")
        for cmd in (
            tray.CMD_TOGGLE_WINDOW,
            tray.CMD_OPEN_PANEL,
            tray.CMD_OPEN_MAINTENANCE,
            tray.CMD_TOGGLE_SERVER,
            tray.CMD_QUIT,
        ):
            controller.handle_command(cmd)
        self.assertEqual(calls, ["toggle", "panel", "maintenance", "server", "quit"])

        # Simulate active tray hide-on-close vs full quit without touching live Tk/server.
        stopped = []

        class _FakeTray:
            def __init__(self, **kwargs):
                self.active = True
                self.kwargs = kwargs

            def start(self):
                return True

            def stop(self):
                self.active = False
                stopped.append("tray_stopped")

        fake_root = SimpleNamespace(
            title=lambda *a: None,
            minsize=lambda *a: None,
            protocol=lambda *a: None,
            iconbitmap=lambda **kw: None,
            after=lambda ms, fn: None,
            withdraw=lambda: stopped.append("withdrawn"),
            deiconify=lambda: stopped.append("shown"),
            lift=lambda: None,
            focus_force=lambda: None,
            state=lambda: "withdrawn",
            destroy=lambda: stopped.append("destroyed"),
            clipboard_clear=lambda: None,
            clipboard_append=lambda val: None,
            update_idletasks=lambda: None,
        )
        fake_ctrl = SimpleNamespace(
            config_path=self.cfg_path,
            project_root=self.root,
            process_manager=SimpleNamespace(is_running=lambda: True),
            stop_local_server=lambda: stopped.append("server_stopped"),
            check_status=lambda **kw: {"url": "http://127.0.0.1:8791", "reachable": False},
        )
        app_inst = object.__new__(desktop_app.DesktopApp)
        app_inst.controller = fake_ctrl
        app_inst.root = fake_root
        app_inst._hidden = False
        app_inst._refresh_busy = False
        app_inst._tray = _FakeTray()
        app_inst.mode_var = SimpleNamespace(get=lambda: "local")
        app_inst.config_var = SimpleNamespace(get=lambda: str(self.cfg_path))
        app_inst.server_url_var = SimpleNamespace(get=lambda: "")
        app_inst.token_var = SimpleNamespace(get=lambda: "")
        app_inst._on_close()
        self.assertEqual(stopped, ["withdrawn"])
        self.assertTrue(app_inst._hidden)
        app_inst.quit_app()
        self.assertEqual(stopped, ["withdrawn", "server_stopped", "tray_stopped", "destroyed"])

    def test_install_desktop_shortcut_builds_pythonw_command_and_icon_without_touching_host(self):
        fake_venv = self.root / ".venv" / "Scripts"
        fake_venv.mkdir(parents=True)
        pythonw = fake_venv / "pythonw.exe"
        pythonw.write_text("", encoding="utf-8")
        desktop_dir = self.root / "Desktop"
        programs_dir = self.root / "Programs"
        recorded = []

        def fake_runner(argv, **kwargs):
            recorded.append((argv, kwargs))
            return SimpleNamespace(
                returncode=0,
                stdout=json.dumps([str(desktop_dir / install_desktop_shortcut.SHORTCUT_NAME),
                                   str(programs_dir / install_desktop_shortcut.SHORTCUT_NAME)]),
                stderr="",
            )

        outcome = install_desktop_shortcut.install_shortcuts(
            project_root=self.root,
            desktop_dir=desktop_dir,
            programs_dir=programs_dir,
            runner=fake_runner,
        )
        self.assertTrue(outcome["ok"])
        self.assertEqual(outcome["target_path"], str(pythonw.resolve()))
        self.assertEqual(outcome["arguments"], f'-m vod.desktop_app --config "{(self.root / "config.json").resolve()}"')
        self.assertTrue(Path(outcome["icon_path"]).is_file())
        self.assertEqual(len(recorded), 1)
        argv, kwargs = recorded[0]
        self.assertEqual(argv[0], "powershell")
        self.assertFalse(kwargs["shell"])
        self.assertIn("WScript.Shell", argv[-1])


if __name__ == "__main__":
    unittest.main()
