"""Channel scheduling, loopback management and recoverable storage integration."""
import http.client
import json
import tempfile
import threading
import unittest
from pathlib import Path
from unittest.mock import Mock, patch

from vod import app
from vod.channel import ChannelService, REQUEST, canonical_channel_url, effective_config
from vod.config import DEFAULTS, validate
from vod.db import DB


class Fixture(unittest.TestCase):
    def setUp(self):
        self.temp = tempfile.TemporaryDirectory(prefix="vod-channel-")
        self.addCleanup(self.temp.cleanup)
        self.cfg = dict(DEFAULTS, data_dir=str(Path(self.temp.name) / "data"),
                        channel_slug="jantoo", broadcaster_id=123, port=0,
                        admin_token="admin-" + "x" * 32, agent_token="agent-" + "y" * 32,
                        kick_client_secret="private-kick-value", minimum_free_gb=0)
        self.db = DB(self.cfg["data_dir"])
        self.channels = ChannelService(self.cfg, self.db)

    def payload(self, slug="jantoo", enabled=True, existing=True):
        return {"url": "https://kick.com/" + slug, "enabled": enabled, "import_existing": existing}


class ChannelSettingsTests(Fixture):
    def test_channel_urls_are_canonical_and_never_arbitrary_network_targets(self):
        for raw in ("https://kick.com/jantoo", "https://www.kick.com/JANTOO/videos/", " https://kick.com/jantoo/ "):
            self.assertEqual(canonical_channel_url(raw), "https://kick.com/jantoo")
        for raw in ("http://kick.com/jantoo", "https://kick.com.evil.test/jantoo", "https://user@kick.com/jantoo",
                    "https://kick.com:443/jantoo", "https://kick.com/jantoo?token=secret", "https://kick.com/jantoo#x",
                    "https://kick.com/jantoo/videos/abc", "https://kick.com/%6aantoo", "https://127.0.0.1/",
                    "https://kick.com/jan too", "https://kick.com/jantoo\\videos", "", None):
            with self.subTest(raw=raw), self.assertRaises(ValueError):
                canonical_channel_url(raw)

    def test_config_channel_url_sets_slug_and_rejects_conflicting_slug(self):
        cfg = dict(DEFAULTS, kick_channel_url="https://kick.com/JANTOO/videos")
        self.assertEqual(validate(cfg)["channel_slug"], "jantoo")
        with self.assertRaises(ValueError):
            validate(dict(DEFAULTS, channel_slug="someone-else", kick_channel_url="https://kick.com/jantoo"))
        with self.assertRaises(ValueError):
            validate(dict(DEFAULTS, channel_slug=42))

    def test_save_persists_nonsecret_settings_and_requests_background_work_only(self):
        original = dict(self.cfg)
        with patch("vod.vod_watch.watch_once") as scan:
            status = self.channels.save(self.payload("another-streamer"))
        scan.assert_not_called()
        self.assertTrue(status["scan_requested"])
        self.assertEqual(status["revision"], 1)
        self.assertEqual(status["url"], "https://kick.com/another-streamer")
        restarted = ChannelService(self.cfg, DB(self.cfg["data_dir"]))
        self.assertTrue(restarted.status()["scan_requested"])
        effective = restarted.config()
        self.assertEqual((effective["channel_slug"], effective["broadcaster_id"]), ("another-streamer", 0))
        self.assertEqual(self.cfg, original)
        self.assertNotIn("private-kick-value", json.dumps(status))

    def test_changed_channel_applies_to_vod_intake_and_status_without_restart(self):
        self.channels.save(self.payload("another-streamer"))
        url = "https://kick.com/another-streamer/videos/01a1bc5a-50f0-7c46-bf5a-c23a3b1cacc1"
        result = app.enqueue_kick_vod(self.cfg, self.db, url)
        self.assertTrue(result["created"])
        self.assertEqual(app.capabilities(self.cfg, self.db)["channel_slug"], "another-streamer")
        self.assertEqual(effective_config(self.cfg, self.db)["broadcaster_id"], 0)
        with self.assertRaises(ValueError):
            app.enqueue_kick_vod(self.cfg, self.db, url.replace("another-streamer", "jantoo"))

    def test_invalid_fields_and_stale_revisions_cannot_change_saved_settings(self):
        first = self.channels.save(self.payload())
        bad = [dict(self.payload(), enabled="true"), dict(self.payload(), import_existing=1),
               dict(self.payload(), dry_run=False), dict(self.payload(), expected_revision=0)]
        for payload in bad:
            with self.subTest(payload=payload), self.assertRaises(ValueError):
                self.channels.save(payload)
        self.assertEqual(self.channels.status()["revision"], first["revision"])
        second = self.channels.save(dict(self.payload(), expected_revision=first["revision"]))
        self.assertEqual(second["revision"], 2)

    def test_disabled_watcher_still_accepts_one_explicit_scan_then_waits(self):
        self.channels.save(self.payload(enabled=False))
        with patch("vod.vod_watch.watch_once", return_value={"ok": True}) as scan:
            self.assertIsNone(self.channels.run_if_due())
            self.channels.request_scan()
            self.assertEqual(self.channels.run_if_due(), {"ok": True})
            self.assertIsNone(self.channels.run_if_due())
        self.assertEqual(scan.call_count, 1)
        self.assertFalse(self.channels.status()["enabled"])
        self.assertFalse(self.channels.status()["scan_requested"])

    def test_newer_request_survives_inflight_scan_and_no_parallel_scan_starts(self):
        self.channels.save(self.payload())
        entered, release = threading.Event(), threading.Event()
        seen, failures = [], []
        def scan(cfg, db):
            seen.append(cfg["channel_slug"])
            if len(seen) == 1:
                entered.set()
                if not release.wait(5):
                    raise RuntimeError("test synchronization timed out")
            return {"ok": True}
        def run():
            try:
                self.channels.run_if_due()
            except Exception as exc:
                failures.append(exc)
        with patch("vod.vod_watch.watch_once", side_effect=scan):
            thread = threading.Thread(target=run)
            thread.start()
            try:
                self.assertTrue(entered.wait(5))
                self.assertIsNone(self.channels.run_if_due())
                saved = self.channels.save(self.payload("new-channel"))
                self.assertFalse(saved["scan_running"])
                self.assertEqual(saved["scan_running_channel"], "jantoo")
                self.assertTrue(saved["scan_requested"])
            finally:
                release.set()
                thread.join(5)
            self.assertFalse(thread.is_alive())
            self.assertEqual(failures, [])
            self.assertTrue(self.channels.status()["scan_requested"])
            self.channels.run_if_due()
        self.assertEqual(seen, ["jantoo", "new-channel"])
        self.assertFalse(self.channels.status()["scan_requested"])

    def test_transient_scan_failure_has_backoff_and_explicit_retry_is_possible(self):
        self.channels.save(self.payload())
        with patch("vod.vod_watch.watch_once", side_effect=RuntimeError("private URL must not appear")):
            with self.assertRaises(RuntimeError):
                self.channels.run_if_due()
        status = self.channels.status()
        self.assertFalse(status["scan_running"])
        self.assertFalse(status["health"]["ok"])
        self.assertNotIn("private URL", status["message"])
        self.assertIsNone(self.channels.run_if_due())
        self.channels.request_scan()
        with patch("vod.vod_watch.watch_once", return_value={"ok": True}):
            self.channels.run_if_due()
        self.assertFalse(self.channels.status()["scan_requested"])

    def test_corrupt_scan_request_fails_closed_with_a_controlled_error(self):
        self.db.setting(REQUEST, {"id": "a" * 24, "revision": 0, "force": True})
        with self.assertRaisesRegex(ValueError, "Tarama"):
            self.channels.status()


class StorageResumeTests(Fixture):
    def waiting_job(self, *, upload=False):
        jid = self.db.enqueue("fixture", "file", "fixture")
        if upload:
            self.db.finish(jid, "prepared", result={"media": ["vod-01.mp4"]})
            self.db.retry(jid, upload=True)
        self.db.claim()
        with patch("vod.db.time.time", return_value=100):
            self.db.wait_for_space(jid, 1000, 200, reserve_bytes=100, retry_after=10)
        return jid

    def test_wait_survives_restart_preserves_upload_phase_and_does_not_spend_retries(self):
        jid = self.waiting_job(upload=True)
        restarted = DB(self.cfg["data_dir"])
        waiting = restarted.get(jid)
        self.assertEqual((waiting["state"], waiting["attempts"], waiting["mode"]), ("waiting_space", 0, "upload"))
        self.assertEqual(waiting["result"], {"media": ["vod-01.mp4"]})
        self.assertIsNone(restarted.claim())
        self.assertEqual(restarted.resume_space(2000, now=109), [])
        self.assertEqual(restarted.resume_space(2000, now=110), [jid])
        resumed = restarted.claim()
        self.assertEqual((resumed["id"], resumed["mode"], resumed["attempts"]), (jid, "upload", 1))

    def test_insufficient_space_updates_status_and_next_check_without_retry_loss(self):
        jid = self.waiting_job()
        self.assertEqual(self.db.resume_space(900, now=110), [])
        waiting = self.db.get(jid)
        self.assertEqual((waiting["attempts"], waiting["next_at"]), (0, 120))
        self.assertEqual(waiting["wait_info"]["free_bytes"], 900)
        self.assertEqual(self.db.resume_space(999, now=120), [])
        self.assertEqual(self.db.resume_space(1000, now=130), [jid])
        self.assertEqual(self.db.counts().get("queued"), 1)

    def test_corrupt_wait_is_blocked_without_releasing_job(self):
        jid = self.waiting_job()
        with self.db.conn() as conn:
            conn.execute("UPDATE jobs SET wait_info=? WHERE id=?", (json.dumps({"required_bytes": "invalid"}), jid))
        self.assertEqual(self.db.resume_space(10000, now=110), [])
        self.assertEqual(self.db.get(jid)["state"], "blocked")
        self.assertIsNone(self.db.claim())


class ChannelAPITests(Fixture):
    def setUp(self):
        super().setUp()
        self.server = app.create_server(self.cfg, self.db, channels=self.channels)
        self.thread = threading.Thread(target=self.server.serve_forever, kwargs={"poll_interval": 0.01}, daemon=True)
        self.thread.start()
        self.addCleanup(self.close_server)

    def close_server(self):
        self.server.shutdown()
        self.server.server_close()
        self.thread.join(3)

    def request(self, method, path, payload=None, *, token="admin", headers=None):
        sent = dict(headers or {})
        if token:
            sent["Authorization"] = "Bearer " + self.cfg[token + "_token"]
        body = None
        if payload is not None:
            body = json.dumps(payload).encode()
            sent["Content-Type"] = "application/json"
        client = http.client.HTTPConnection("127.0.0.1", self.server.server_port, timeout=3)
        try:
            client.request(method, path, body=body, headers=sent)
            response = client.getresponse()
            return response.status, json.loads(response.read())
        finally:
            client.close()

    def test_only_admin_can_read_or_change_channel_and_cross_origin_write_is_rejected(self):
        for token in (None, "agent"):
            for method, route, payload in (("GET", "/api/channel", None), ("GET", "/api/channel/vods", None),
                                           ("POST", "/api/channel", self.payload()), ("POST", "/api/channel/scan", {})):
                with self.subTest(token=token, route=route):
                    self.assertEqual(self.request(method, route, payload, token=token)[0], 401)
        self.assertEqual(self.request("POST", "/api/channel", self.payload(), headers={"Origin": "https://evil.test"})[0], 403)
        self.assertEqual(self.channels.status()["revision"], 0)

    def test_save_and_scan_return_accepted_without_network_or_secrets(self):
        with patch("vod.vod_watch.watch_once") as scan:
            code, saved = self.request("POST", "/api/channel", self.payload())
            self.assertEqual(code, 202)
            self.assertTrue(saved["scan_requested"])
            self.assertEqual(self.request("POST", "/api/channel/scan", {})[0], 202)
            code, listing = self.request("GET", "/api/channel/vods")
            self.assertEqual(code, 200)
        scan.assert_not_called()
        self.assertEqual(listing["items"], [])
        code, status = self.request("GET", "/api/channel")
        self.assertEqual(code, 200)
        self.assertNotIn("private-kick-value", json.dumps(status))
        self.assertNotIn(self.cfg["admin_token"], json.dumps(status))

    def test_invalid_save_preserves_current_channel(self):
        self.request("POST", "/api/channel", self.payload())
        code, error = self.request("POST", "/api/channel", dict(self.payload(), url="https://evil.test/"))
        self.assertEqual(code, 400)
        self.assertIn("error", error)
        self.assertEqual(self.request("GET", "/api/channel")[1]["url"], "https://kick.com/jantoo")

    def test_storage_failure_returns_controlled_503_without_internal_detail(self):
        with patch.object(self.channels, "catalog", side_effect=RuntimeError("private database path")):
            code, result = self.request("GET", "/api/channel/vods")
        self.assertEqual(code, 503)
        self.assertNotIn("private database path", json.dumps(result))

    def test_logical_catalog_failure_is_not_reported_as_an_empty_successful_archive(self):
        with patch.object(self.channels, "catalog", return_value={"ok": False, "items": [], "error_code": "state_failed"}):
            code, result = self.request("GET", "/api/channel/vods")
        self.assertEqual(code, 503)
        self.assertIn("error", result)
        self.assertNotIn("items", result)


class WorkerSupervisorTests(Fixture):
    def test_failed_terminal_write_is_recovered_before_next_claim(self):
        jid = self.db.enqueue("fixture", "file", "fixture")
        stop = Mock()
        stopped = [False]
        polls = [0]
        def is_stopped():
            polls[0] += 1
            return stopped[0] or polls[0] > 10
        stop.is_set.side_effect = is_stopped
        attempts = []
        def once(cfg, db):
            job = db.claim()
            self.assertIsNotNone(job)
            self.assertEqual(job["id"], jid)
            attempts.append(job["attempts"])
            if len(attempts) == 1:
                raise RuntimeError("simulated failed terminal write")
            db.finish(jid, "prepared")
            stopped[0] = True
            return True
        with patch("vod.app.once", side_effect=once):
            app._processing_loop(self.channels, self.db, stop, Mock())
        self.assertEqual(attempts, [1, 2])
        self.assertEqual(self.db.get(jid)["state"], "prepared")
        stop.wait.assert_called_once_with(5)

    def test_kick_outage_does_not_skip_youtube_processing_monitor(self):
        cfg = dict(self.cfg, kick_client_id="client")
        kick = Mock()
        kick.poll.side_effect = RuntimeError("temporary Kick outage")
        heartbeats = Mock()
        with patch("vod.app.monitor_processing") as monitor:
            app._poll_platforms(cfg, kick, self.db, heartbeats)
        monitor.assert_called_once_with(cfg, self.db)
        self.assertTrue(any(call.args[:2] == ("kick_api", False) for call in heartbeats.call_args_list))
        self.assertTrue(any(call.args == ("youtube_processing",) for call in heartbeats.call_args_list))


if __name__ == "__main__":
    unittest.main()
