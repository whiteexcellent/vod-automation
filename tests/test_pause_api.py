"""Pause boundaries through loopback HTTP and fake platform transports only."""

import contextlib
import http.client
import io
import json
import os
import tempfile
import threading
import time
import unittest
from pathlib import Path
from types import SimpleNamespace
from unittest.mock import Mock, patch

from vod import app, kick_vod, media, runtime, youtube
from vod.agent import AgentClient, Spool, deliver_once
from vod.channel import ChannelService, REQUEST
from vod.config import DEFAULTS, validate
from vod.db import DB
from vod.errors import Paused, Retry
from vod.kick import Kick


class Fixture(unittest.TestCase):
    def setUp(self):
        self.temp = tempfile.TemporaryDirectory(prefix="vod-pause-")
        self.addCleanup(self.temp.cleanup)
        self.root = Path(self.temp.name)
        self.cfg = dict(DEFAULTS, data_dir=str(self.root / "data"), channel_slug="jantoo",
                        kick_channel_url="https://kick.com/jantoo", minimum_free_gb=0,
                        bind="127.0.0.1", port=0, admin_token="a" * 32, agent_token="b" * 32,
                        server_url="http://127.0.0.1:8787", recording_allow_unmatched=True,
                        youtube_token=str(self.root / "missing-token.json"))
        self.db = DB(self.cfg["data_dir"])

    def pause(self):
        return runtime.save(self.cfg, self.db, {"paused": True})

    def recording(self, *, attempts=3):
        path = self.root / "fixture.mkv"
        path.write_bytes(b"fake local recording")
        os.utime(path, (10, 10))
        spool = Spool(self.root / "agent")
        rid = spool.enqueue(path)
        spool.update(rid, attempts=attempts, transfer_id="f" * 64)
        return spool, rid


class PauseAPITests(Fixture):
    def setUp(self):
        super().setUp()
        self.channels = ChannelService(self.cfg, self.db)
        self.kick = Mock()
        self.server = app.create_server(self.cfg, self.db, kick=self.kick, channels=self.channels)
        self.thread = threading.Thread(target=self.server.serve_forever,
                                       kwargs={"poll_interval": 0.01}, daemon=True)
        self.thread.start()
        self.addCleanup(self.close_server)

    def close_server(self):
        self.server.shutdown()
        self.server.server_close()
        self.thread.join(3)

    def request(self, method, path, payload=None, *, token="admin", headers=None, raw=None):
        sent = dict(headers or {})
        if token:
            sent["Authorization"] = "Bearer " + self.cfg[token + "_token"]
        body = raw
        if payload is not None:
            body = json.dumps(payload).encode()
            sent["Content-Type"] = "application/json"
        client = http.client.HTTPConnection("127.0.0.1", self.server.server_port, timeout=3)
        try:
            client.request(method, path, body=body, headers=sent)
            response = client.getresponse()
            return response.status, json.loads(response.read()), dict(response.getheaders())
        finally:
            client.close()

    def test_only_admin_controls_runtime_and_cross_origin_write_is_rejected(self):
        for token in (None, "agent"):
            self.assertEqual(self.request("GET", "/api/runtime", token=token)[0], 401)
            self.assertEqual(self.request("POST", "/api/runtime", {"paused": True}, token=token)[0], 401)
        self.assertEqual(self.request("POST", "/api/runtime", {"paused": True},
                                      headers={"Origin": "https://untrusted.invalid"})[0], 403)
        code, state, _ = self.request("GET", "/api/runtime")
        self.assertEqual(code, 200)
        self.assertFalse(state["paused"])
        self.assertEqual(state["revision"], 0)

    def test_persistent_pause_preserves_waiting_job_and_pending_channel_request(self):
        jid = self.db.enqueue("fake-source", "file", "fixture")
        self.db.claim()
        self.db.wait_for_space(jid, 1000, 1, retry_after=10)
        self.channels.save({"url": "https://kick.com/jantoo", "enabled": True, "import_existing": True})
        before, request = self.db.get(jid), self.db.setting(REQUEST)
        code, state, _ = self.request("POST", "/api/runtime", {"paused": True, "expected_revision": 0})
        self.assertEqual(code, 200)
        reopened = DB(self.cfg["data_dir"])
        self.assertTrue(runtime.status(self.cfg, reopened)["paused"])
        self.assertEqual(self.request("GET", "/api/status")[1]["runtime"], state)
        self.assertIsNone(reopened.claim())
        self.assertEqual(reopened.resume_space(10**9, now=time.time() + 100), [])
        self.assertEqual(reopened.get(jid), before)
        self.assertEqual(reopened.setting(REQUEST), request)

    def test_resume_requires_current_revision_and_never_runs_work_in_http_handler(self):
        state = self.pause()
        with patch("vod.app.once") as worker, patch("vod.vod_watch.watch_once") as scan:
            self.assertEqual(self.request("POST", "/api/runtime", {"paused": False, "expected_revision": 0})[0], 400)
            self.assertTrue(runtime.is_paused(self.cfg, self.db))
            code, saved, _ = self.request("POST", "/api/runtime",
                                          {"paused": False, "expected_revision": state["revision"]})
            self.assertEqual(code, 200)
            self.assertFalse(saved["paused"])
            self.assertTrue(self.channels.wake.is_set())
            worker.assert_not_called()
            scan.assert_not_called()

    def test_invalid_runtime_payload_does_not_change_pause(self):
        self.pause()
        for payload in ({}, {"paused": "false"}, {"paused": 0}, {"paused": None},
                        {"paused": False, "dry_run": False}, {"paused": False, "expected_revision": True}):
            with self.subTest(payload=payload):
                self.assertEqual(self.request("POST", "/api/runtime", payload)[0], 400)
                self.assertTrue(runtime.is_paused(self.cfg, self.db))

    def test_channel_settings_can_be_saved_while_explicit_scan_is_paused(self):
        self.pause()
        with patch("vod.vod_watch.watch_once") as scan:
            payload = {"url": "https://kick.com/jantoo", "enabled": True, "import_existing": True}
            self.assertEqual(self.request("POST", "/api/channel", payload)[0], 202)
            saved_request = self.db.setting(REQUEST)
            code, body, _ = self.request("POST", "/api/channel/scan", {})
            self.assertEqual((code, body["code"]), (409, "automation_paused"))
            self.channels.run_if_due()
            scan.assert_not_called()
            self.assertEqual(self.db.setting(REQUEST), saved_request)
            self.assertEqual(self.db.list(), [])

    def test_webhook_and_transfer_pause_before_signature_fetch_and_body_processing(self):
        self.pause()
        requests = (("POST", "/webhook/kick", None, "malformed"),
                    ("POST", "/api/transfers", "agent", "malformed"),
                    ("POST", "/api/transfers/" + "a" * 64 + "/complete", "agent", "malformed"),
                    ("PUT", "/api/transfers/" + "a" * 64, "agent", "small-part"))
        for method, path, token, raw in requests:
            code, body, headers = self.request(method, path, token=token, raw=raw)
            self.assertEqual((code, body["code"], headers["Retry-After"]), (503, "automation_paused", "300"))
        self.kick.verify.assert_not_called()
        self.kick.accept.assert_not_called()
        self.assertEqual(self.db.list(), [])


class PauseBoundaryTests(Fixture):
    def test_network_cli_commands_fail_before_constructing_kick_or_claiming_a_job(self):
        jid = self.db.enqueue("fake-source", "file", "fixture")
        self.pause()
        for command in ("once", "scan-vods", "authorize", "subscribe", "agent"):
            with self.subTest(command=command), patch("sys.argv", ["vod", command]), \
                    patch("vod.app.load", return_value=self.cfg), patch("vod.app.Kick") as kick, \
                    contextlib.redirect_stderr(io.StringIO()), self.assertRaises(SystemExit) as caught:
                app.main()
            self.assertEqual(caught.exception.code, 2)
            kick.assert_not_called()
        self.assertEqual((self.db.get(jid)["state"], self.db.get(jid)["attempts"]), ("queued", 0))

    def test_paused_platform_poll_skips_both_platform_clients(self):
        self.pause()
        kick = Mock()
        with patch("vod.app.monitor_processing") as monitor:
            app._poll_platforms(dict(self.cfg, kick_client_id="client", kick_client_secret="secret", broadcaster_id=1),
                                kick, self.db, Mock())
            kick.poll.assert_not_called()
            monitor.assert_not_called()

    def test_existing_kick_client_checks_persisted_pause_before_network(self):
        http = Mock()
        kick = Kick(self.cfg, self.db, http)
        self.pause()
        for call in (kick._refresh_key, kick.auth, kick.poll, lambda: kick._get("/channels")):
            with self.assertRaises(Paused):
                call()
        http.get.assert_not_called()
        http.post.assert_not_called()

    def test_pause_during_kick_token_refresh_prevents_following_channel_request(self):
        http = Mock()
        def refresh(*args, **kwargs):
            self.pause()
            return SimpleNamespace(status_code=200, json=lambda: {"access_token": "fake", "expires_in": 60})
        http.post.side_effect = refresh
        kick = Kick(self.cfg, self.db, http)
        with self.assertRaises(Paused):
            kick._get("/channels")
        http.get.assert_not_called()

    def test_youtube_fresh_pause_blocks_existing_client_constructor_and_authorize(self):
        http = Mock()
        client = youtube.YouTube(self.cfg, self.db, http=http)
        self.pause()
        for call in (lambda: client._request("get", "https://www.googleapis.com/youtube/v3/channels"),
                     lambda: youtube.YouTube(self.cfg, self.db, http=http),
                     lambda: youtube.authorize(self.cfg, db=self.db)):
            with self.assertRaises(Paused):
                call()
        http.get.assert_not_called()
        http.post.assert_not_called()

    def test_public_vod_helpers_do_not_create_downloader_when_config_is_paused(self):
        cfg = dict(self.cfg, automation_paused=True)
        folder = self.root / "media-job"
        url = "https://kick.com/jantoo/videos/12345678-1234-1234-1234-123456789abc"
        with patch("vod.kick_vod._client") as factory:
            for call in (lambda: kick_vod.info(cfg, url), lambda: kick_vod.archive(cfg),
                         lambda: kick_vod.download(cfg, {"source": url}, folder)):
                with self.assertRaises(Paused):
                    call()
            factory.assert_not_called()
        self.assertFalse(folder.exists())

    def test_wrapped_downloader_pause_keeps_its_semantics(self):
        paused = Paused("operator pause")
        outer = RuntimeError("downloader wrapped its progress hook")
        outer.__cause__ = paused
        self.assertIs(kick_vod._error(outer), paused)

    def test_direct_download_pause_precedes_dns_and_directory_creation(self):
        self.pause()
        folder = self.root / "download"
        job = {"kind": "vod", "source": "https://media.example.invalid/video"}
        with patch("vod.media.socket.getaddrinfo") as dns, patch("requests.get") as get:
            with self.assertRaises(Paused):
                media.source_file(job, self.cfg, folder, db=self.db)
            dns.assert_not_called()
            get.assert_not_called()
        self.assertFalse(folder.exists())

    def test_pause_between_direct_download_chunks_preserves_partial_without_committing(self):
        response = Mock(status_code=200, headers={"Content-Length": "8"})
        def chunks(*args):
            yield b"abcd"
            self.pause()
            yield b"efgh"
        response.iter_content.side_effect = chunks
        response.__enter__ = Mock(return_value=response)
        response.__exit__ = Mock(return_value=False)
        folder = self.root / "download"
        job = {"kind": "vod", "source": "https://media.example.invalid/video"}
        with patch("vod.media.validate_vod_url", return_value=job["source"]), \
                patch("requests.get", return_value=response), patch("vod.media.probe") as probe:
            with self.assertRaises(Paused):
                media.source_file(job, self.cfg, folder, db=self.db)
            probe.assert_not_called()
        self.assertEqual((folder / "source.partial").read_bytes(), b"abcd")
        self.assertFalse((folder / "source.media").exists())
        self.assertFalse((folder / "source.json").exists())

    def test_local_agent_pause_keeps_recording_state_and_attempts(self):
        spool, rid = self.recording()
        before = spool.list()[0]
        self.pause()
        client = Mock()
        self.assertFalse(deliver_once(self.cfg, spool, client, db=self.db))
        client.send.assert_not_called()
        self.assertEqual(spool.list()[0], before)

    def test_remote_agent_pause_preserves_attempts_and_honors_server_cooldown(self):
        spool, rid = self.recording()
        response = SimpleNamespace(status_code=503, headers={"Retry-After": "300"},
                                   json=lambda: {"code": "automation_paused"})
        http = Mock()
        http.request.return_value = response
        client = AgentClient(self.cfg, http=http)
        with patch("vod.agent.time.time", return_value=1000):
            self.assertFalse(deliver_once(self.cfg, spool, client))
            saved = spool.list()[0]
            self.assertEqual((saved["id"], saved["state"], saved["attempts"], saved["transfer_id"], saved["next_at"]),
                             (rid, "queued", 3, "f" * 64, 1300))
            self.assertFalse(deliver_once(self.cfg, spool, client))
        self.assertEqual(http.request.call_count, 1)

    def test_only_explicit_remote_pause_avoids_retry_classification_and_delay_is_bounded(self):
        http = Mock()
        client = AgentClient(self.cfg, http=http)
        for payload in ({}, [], {"code": "other_error"}):
            http.request.return_value = SimpleNamespace(status_code=503, headers={}, json=lambda: payload)
            with self.assertRaises(Retry):
                client.request("POST", "/api/transfers", json={})
        for raw, expected in (("nonsense", 300), (True, 300), ("999999999999", 86400), ("-100", 1)):
            http.request.return_value = SimpleNamespace(status_code=503, headers={"Retry-After": raw},
                                                        json=lambda: {"code": "automation_paused"})
            with self.assertRaises(Paused) as caught:
                client.request("POST", "/api/transfers", json={})
            self.assertEqual(caught.exception.retry_after, expected)

    def test_pause_config_requires_a_json_boolean(self):
        for invalid in (0, 1, "false", None):
            with self.subTest(invalid=invalid), self.assertRaisesRegex(ValueError, "automation_paused"):
                validate(dict(self.cfg, automation_paused=invalid))


if __name__ == "__main__":
    unittest.main()
