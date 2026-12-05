"""Focused audit reproduction, using a temporary DB and loopback HTTP only."""

import contextlib
import http.client
import io
import json
import tempfile
import threading
import unittest
from pathlib import Path
from unittest.mock import Mock, patch

from vod import app, runtime
from vod.channel import ChannelService
from vod.config import DEFAULTS
from vod.db import DB


class AuditAPIProofs(unittest.TestCase):
    def setUp(self):
        temporary = tempfile.TemporaryDirectory(prefix="vod-audit-api-")
        self.addCleanup(temporary.cleanup)
        root = Path(temporary.name)
        self.cfg = dict(DEFAULTS, data_dir=str(root / "data"), channel_slug="jantoo",
                        kick_channel_url="https://kick.com/jantoo", kick_vod_watch_enabled=True,
                        automation_paused=True, bind="127.0.0.1", port=0, minimum_free_gb=0,
                        admin_token="offline-synthetic-admin-credential",
                        youtube_client_secrets=str(root / "client.json"), youtube_token=str(root / "token.json"))
        self.db = DB(self.cfg["data_dir"])
        self.channels = ChannelService(self.cfg, self.db)
        self.server = app.create_server(self.cfg, self.db, kick=Mock(), channels=self.channels)
        self.thread = threading.Thread(target=self.server.serve_forever, kwargs={"poll_interval":0.01}, daemon=True)
        self.thread.start()
        self.addCleanup(self.close_server)

    def close_server(self):
        self.server.shutdown()
        self.server.server_close()
        self.thread.join(3)

    def request(self, method, path, payload=None):
        client = http.client.HTTPConnection("127.0.0.1", self.server.server_port, timeout=3)
        headers = {"Authorization":"Bearer " + self.cfg["admin_token"]}
        if payload is not None:
            headers["Content-Type"] = "application/json"
        try:
            client.request(method, path, body=None if payload is None else json.dumps(payload).encode(), headers=headers)
            response = client.getresponse()
            return response.status, json.loads(response.read())
        finally:
            client.close()

    def test_stale_channel_draft_cannot_reenable_newer_disabled_setting(self):
        _, baseline = self.request("GET", "/api/channel")
        old_body = {name:baseline[name] for name in ("url", "enabled", "import_existing")}
        code, newer = self.request("POST", "/api/channel", dict(old_body, enabled=False, expected_revision=baseline["revision"]))
        self.assertEqual(code, 202)
        self.assertFalse(newer["enabled"])
        # This is exactly the field set produced by panel.submitChannel().
        old_body["import_existing"] = False
        old_body["expected_revision"] = baseline["revision"]
        code, stale = self.request("POST", "/api/channel", old_body)
        self.assertEqual(code, 400)
        latest = self.request("GET", "/api/channel")[1]
        self.assertFalse(latest["enabled"])
        self.assertFalse(latest["scan_requested"])
        self.assertTrue(latest["import_existing"])
        self.assertEqual(latest["revision"], newer["revision"])
        self.assertTrue(runtime.is_paused(self.cfg, self.db))

    def test_invalid_review_title_is_rejected_before_persistence(self):
        jid = self.db.enqueue("synthetic-fixture", "file", "Original title")
        for title in ("Rejected\u0000title", "Rejected\u0007title", "Rejected\ud800title"):
            with self.subTest(title=ascii(title)):
                code, _ = self.request("POST", f"/api/jobs/{jid}/review", {"title":title})
                self.assertEqual(code, 400)
                self.assertIsNone(self.db.get(jid)["review"])
                self.assertEqual(self.db.get(jid)["title"], "Original title")

    def test_invalid_runtime_requires_safe_paused_repair_then_explicit_resume(self):
        with self.db.conn() as connection:
            connection.execute("INSERT OR REPLACE INTO settings(key,value) VALUES(?,?)", (runtime.SETTINGS,"null"))
        code, before = self.request("GET", "/api/runtime")
        self.assertEqual(code, 200)
        self.assertTrue(before["configuration_error"])
        self.assertTrue(before["paused"])
        self.assertEqual(before["revision"], 0)
        for payload in ({"paused":False, "expected_revision":0}, {"paused":False}, {"paused":True}, {"paused":True, "expected_revision":1}):
            code, _ = self.request("POST", "/api/runtime", payload)
            self.assertEqual(code, 400)
            self.assertEqual(self.request("GET", "/api/runtime")[1], before)
        code, repaired = self.request("POST", "/api/runtime", {"paused":True, "expected_revision":0})
        self.assertEqual(code, 200)
        self.assertTrue(repaired["paused"])
        self.assertFalse(repaired["configuration_error"])
        self.assertEqual(repaired["revision"], 1)
        code, _ = self.request("POST", "/api/runtime", {"paused":False, "expected_revision":0})
        self.assertEqual(code, 400)
        self.assertEqual(self.request("GET", "/api/runtime")[1], repaired)
        code, resumed = self.request("POST", "/api/runtime", {"paused":False, "expected_revision":1})
        self.assertEqual(code, 200)
        self.assertFalse(resumed["paused"])

    def test_cli_pause_repairs_corruption_and_resume_remains_separate(self):
        with self.db.conn() as connection:
            connection.execute("INSERT OR REPLACE INTO settings(key,value) VALUES(?,?)", (runtime.SETTINGS,"null"))
        config = Path(self.cfg["data_dir"]).parent / "config.json"
        config.write_text(json.dumps(dict(self.cfg, port=8787)), encoding="utf-8")
        with patch("sys.argv", ["vod.app", "--config", str(config), "resume"]), contextlib.redirect_stderr(io.StringIO()):
            with self.assertRaises(SystemExit) as rejected:
                app.main()
        self.assertEqual(rejected.exception.code, 2)
        self.assertTrue(runtime.status(self.cfg, self.db)["configuration_error"])
        output = io.StringIO()
        with patch("sys.argv", ["vod.app", "--config", str(config), "pause"]), contextlib.redirect_stdout(output):
            app.main()
        repaired = json.loads(output.getvalue())
        self.assertTrue(repaired["paused"])
        self.assertFalse(repaired["configuration_error"])
        output = io.StringIO()
        with patch("sys.argv", ["vod.app", "--config", str(config), "resume"]), contextlib.redirect_stdout(output):
            app.main()
        self.assertFalse(json.loads(output.getvalue())["paused"])


if __name__ == "__main__":
    unittest.main()
