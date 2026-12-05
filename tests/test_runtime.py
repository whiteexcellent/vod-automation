"""Pause regressions use isolated SQLite stores and fake media/transports only."""

import json
import tempfile
import unittest
from pathlib import Path
from unittest.mock import Mock, patch

from PIL import Image

from vod import publishing, runtime, worker
from vod.channel import ACK, REQUEST, ChannelService
from vod.config import DEFAULTS
from vod.db import DB
from vod.errors import Paused, Retry


class RuntimeTests(unittest.TestCase):
    def setUp(self):
        self.temp = tempfile.TemporaryDirectory(prefix="vod-runtime-")
        self.addCleanup(self.temp.cleanup)
        self.root = Path(self.temp.name)
        self.cfg = dict(DEFAULTS, data_dir=str(self.root / "data"), channel_slug="jantoo",
                        automation_paused=False, minimum_free_gb=0, youtube_made_for_kids=False)
        self.db = DB(self.cfg["data_dir"])

    def pause(self, value=True):
        return runtime.save(self.cfg, self.db, {"paused": value})

    def queued(self, source="fixture"):
        return self.db.enqueue(source, "file", "Pause fixture")

    def raw_setting(self, value):
        with self.db.conn() as connection:
            connection.execute("INSERT OR REPLACE INTO settings VALUES(?,?)", (runtime.SETTINGS, value))

    def prepared(self):
        jid = self.queued()
        folder = Path(self.cfg["data_dir"]) / "jobs" / jid
        folder.mkdir(parents=True)
        (folder / "vod-01.mp4").write_bytes(b"fake-media")
        Image.new("RGB", (32, 18), "navy").save(folder / "thumbnail.jpg")
        result = {"media": ["vod-01.mp4"], "thumbnail": "thumbnail.jpg", "videos": [], "warnings": []}
        self.db.finish(jid, "prepared", result=result)
        return jid, folder, result

    def uploaded(self):
        jid, folder, result = self.prepared()
        cover = publishing.cover_record(folder, "thumbnail.jpg")
        result["publication"] = dict(publishing.resolve(self.cfg, self.db, self.db.get(jid), "Pause fixture"),
                                     description="", cover=cover)
        result["videos"] = [{"id": "video-id", "file": "vod-01.mp4", "expected_privacy": "private",
                             "thumbnail": {"required": True, "state": "applied", "sha256": cover["sha256"]}}]
        self.db.finish(jid, "uploaded", result=result)
        self.cfg["dry_run"] = False
        return jid

    def channels(self):
        return ChannelService(self.cfg, self.db)

    def test_missing_setting_uses_strict_config_default_and_copy_is_immutable(self):
        self.assertFalse(runtime.status(self.cfg, self.db)["paused"])
        original = dict(self.cfg, automation_paused=True, nested={"value": 1})
        effective = runtime.effective_config(original, self.db)
        effective["nested"]["value"] = 2
        self.assertEqual(original["nested"], {"value": 1})
        self.assertTrue(effective["automation_paused"])
        for value in ("false", 0, 1, None, [], {}):
            with self.subTest(value=value):
                state = runtime.status(dict(self.cfg, automation_paused=value), self.db)
                self.assertTrue(state["paused"])
                self.assertTrue(state["configuration_error"])

    def test_pause_and_explicit_resume_survive_restart_and_override_config(self):
        first = self.pause()
        self.assertEqual(first["revision"], 1)
        reopened = DB(self.cfg["data_dir"])
        self.assertTrue(runtime.is_paused(self.cfg, reopened))
        second = runtime.save(self.cfg, reopened, {"paused": False, "expected_revision": 1})
        self.assertEqual(second["revision"], 2)
        self.assertFalse(runtime.is_paused(dict(self.cfg, automation_paused=True), reopened))

    def test_save_rejects_nonboolean_unknown_fields_and_stale_revision(self):
        before = self.pause()
        invalid = [None, [], {}, {"paused": 1}, {"paused": "false"},
                   {"paused": False, "resume_at": 100}, {"paused": False, "expected_revision": True},
                   {"paused": False, "expected_revision": -1}, {"paused": False, "expected_revision": 0}]
        for payload in invalid:
            with self.subTest(payload=payload), self.assertRaises(ValueError):
                runtime.save(self.cfg, self.db, payload)
        self.assertEqual(runtime.status(self.cfg, self.db), before)

    def test_malformed_persisted_records_including_json_null_fail_closed(self):
        values = ["{", "null", "[]", "false", json.dumps({"paused": False}),
                  json.dumps({"paused": 0, "revision": 1, "updated_at": 1}),
                  json.dumps({"paused": False, "revision": True, "updated_at": 1}),
                  json.dumps({"paused": False, "revision": 0, "updated_at": 1}),
                  json.dumps({"paused": False, "revision": 1, "updated_at": float("nan")}),
                  json.dumps({"paused": False, "revision": 1, "updated_at": -1}),
                  json.dumps({"paused": False, "revision": 1, "updated_at": True})]
        jid = self.queued()
        for value in values:
            with self.subTest(value=value):
                self.raw_setting(value)
                self.assertTrue(runtime.status(self.cfg, self.db)["configuration_error"])
                with self.assertRaises(Paused):
                    runtime.require_active(self.cfg, self.db)
                self.assertIsNone(self.db.claim())
        self.assertEqual(self.db.get(jid)["attempts"], 0)

    def test_corrupt_record_needs_paused_repair_before_explicit_resume(self):
        self.raw_setting("null")
        for payload in ({"paused": False, "expected_revision": 0}, {"paused": False}):
            with self.assertRaises(ValueError):
                runtime.save(self.cfg, self.db, payload)
        repaired = runtime.save(self.cfg, self.db, {"paused": True, "expected_revision": 0})
        self.assertFalse(repaired["configuration_error"])
        self.assertTrue(repaired["paused"])
        self.assertEqual(repaired["revision"], 1)
        resumed = runtime.save(self.cfg, self.db, {"paused": False, "expected_revision": 1})
        self.assertFalse(resumed["paused"])

    def test_unreadable_database_fails_closed_without_exposing_internal_error(self):
        with patch.object(self.db, "conn", side_effect=OSError("PRIVATE DATABASE PATH")):
            current = runtime.status(self.cfg, self.db)
            with self.assertRaises(Paused):
                runtime.require_active(self.cfg, self.db)
        self.assertTrue(current["paused"])
        self.assertTrue(current["configuration_error"])
        self.assertNotIn("PRIVATE", json.dumps(current))

    def test_setting_only_protocol_store_remains_supported(self):
        class MemoryDB:
            value = None
            def setting(self, key):
                return self.value
        db = MemoryDB()
        runtime.require_active(self.cfg, db)
        db.value = {"paused": True, "revision": 1, "updated_at": 10}
        with self.assertRaises(Paused):
            runtime.require_active(self.cfg, db)
        db.value = {"paused": False}
        self.assertTrue(runtime.status(self.cfg, db)["configuration_error"])

    def test_direct_claim_cannot_bypass_persisted_pause_or_spend_attempts(self):
        jid = self.queued()
        before = self.db.get(jid)
        self.pause()
        reopened = DB(self.cfg["data_dir"])
        self.assertIsNone(reopened.claim())
        self.assertEqual(reopened.get(jid), before)
        self.pause(False)
        self.assertEqual(reopened.claim()["id"], jid)

    def test_defer_preserves_upload_result_and_rolls_back_only_current_attempt(self):
        jid, _, result = self.prepared()
        self.db.retry(jid, upload=True)
        with self.db.conn() as connection:
            connection.execute("UPDATE jobs SET attempts=2 WHERE id=?", (jid,))
        self.assertEqual(self.db.claim()["attempts"], 3)
        self.assertTrue(self.db.defer_paused(jid))
        self.assertFalse(self.db.defer_paused(jid))
        job = self.db.get(jid)
        self.assertEqual((job["state"], job["mode"], job["attempts"]), ("queued", "upload", 2))
        self.assertEqual(job["result"], result)

    def test_paused_worker_does_not_claim_or_process_any_job(self):
        jid = self.queued()
        self.pause()
        with patch.object(self.db, "claim", wraps=self.db.claim) as claim, patch.object(worker, "process") as process:
            self.assertFalse(worker.once(self.cfg, self.db))
        claim.assert_not_called()
        process.assert_not_called()
        self.assertEqual(self.db.get(jid)["attempts"], 0)

    def test_direct_worker_config_pause_prevents_cli_bypass_without_saved_setting(self):
        jid = self.queued()
        with patch.object(worker, "process") as process:
            self.assertFalse(worker.once(dict(self.cfg, automation_paused=True), self.db))
        process.assert_not_called()
        self.assertEqual(self.db.get(jid)["state"], "queued")

    def test_pause_between_claim_and_process_releases_job_without_retry_loss(self):
        jid = self.queued()
        claim = self.db.claim
        def paused_claim():
            job = claim()
            self.pause()
            return job
        with patch.object(self.db, "claim", side_effect=paused_claim), patch.object(worker, "source_file") as source:
            self.assertTrue(worker.once(self.cfg, self.db))
        source.assert_not_called()
        self.assertEqual((self.db.get(jid)["state"], self.db.get(jid)["attempts"]), ("queued", 0))

    def test_pause_preserves_waiting_space_record_even_when_free_space_is_sufficient(self):
        jid = self.queued()
        self.db.claim()
        self.db.wait_for_space(jid, 100, 10, retry_after=30)
        before = self.db.get(jid)
        self.pause()
        self.assertEqual(self.db.resume_space(1000, now=before["next_at"] + 1), [])
        self.assertEqual(self.db.get(jid), before)
        self.pause(False)
        self.assertEqual(self.db.resume_space(1000, now=before["next_at"] + 1), [jid])
        self.assertEqual(self.db.get(jid)["attempts"], 0)

    def test_channel_save_is_allowed_while_paused_and_pending_scan_survives_restart(self):
        self.pause()
        channels = self.channels()
        saved = channels.save({"url": "https://kick.com/jantoo", "enabled": True, "import_existing": True})
        self.assertTrue(saved["automation_paused"])
        self.assertTrue(saved["scan_requested"])
        request = self.db.setting(REQUEST)
        with patch("vod.vod_watch.watch_once") as watcher:
            self.assertIsNone(channels.run_if_due())
            self.assertIsNone(self.channels().run_if_due())
        watcher.assert_not_called()
        self.assertEqual(self.db.setting(REQUEST), request)
        self.assertIsNone(self.db.setting(ACK))
        self.assertIsNone(channels.status()["next_scan_at"])

    def test_explicit_scan_while_paused_does_not_overwrite_existing_request(self):
        channels = self.channels()
        channels.save({"url": "https://kick.com/jantoo", "enabled": True, "import_existing": True})
        request = self.db.setting(REQUEST)
        self.pause()
        with self.assertRaises(Paused):
            channels.request_scan()
        self.assertEqual(self.db.setting(REQUEST), request)

    def test_paused_inflight_channel_scan_is_not_acknowledged_and_resume_retries(self):
        channels = self.channels()
        channels.save({"url": "https://kick.com/jantoo", "enabled": True, "import_existing": True})
        request = self.db.setting(REQUEST)
        def paused_scan(*args):
            self.pause()
            raise Paused("fixture pause")
        with patch("vod.vod_watch.watch_once", side_effect=paused_scan):
            self.assertIsNone(channels.run_if_due())
        self.assertFalse(channels.status()["scan_running"])
        self.assertIsNone(self.db.setting(ACK))
        self.assertEqual(self.db.setting(REQUEST), request)
        self.pause(False)
        with patch("vod.vod_watch.watch_once", return_value={"ok": True}) as watcher:
            self.assertEqual(channels.run_if_due(), {"ok": True})
        watcher.assert_called_once()
        self.assertEqual(self.db.setting(ACK), request["id"])

    def test_direct_process_checks_pause_before_source_or_folder_work(self):
        jid = self.queued()
        self.pause()
        with patch.object(worker, "source_file") as source, self.assertRaises(Paused):
            worker.process(self.db.get(jid), self.cfg, self.db)
        source.assert_not_called()
        self.assertFalse((Path(self.cfg["data_dir"]) / "jobs" / jid).exists())

    def test_kick_progress_pause_is_checked_before_notice_throttle(self):
        url = "https://kick.com/jantoo/videos/01a1bc5a-50f0-7c46-bf5a-c23a3b1cacc1"
        jid = self.db.enqueue(url, "kick_vod", "Fixture")
        def download(cfg, job, folder, progress):
            progress({"downloaded_bytes": 1})
            self.pause()
            progress({"downloaded_bytes": 2})
            raise AssertionError("Pause must stop before returning media")
        with patch("vod.kick_vod.download", side_effect=download), patch.object(worker, "prepare") as prepare:
            self.assertTrue(worker.once(self.cfg, self.db))
        prepare.assert_not_called()
        self.assertEqual((self.db.get(jid)["state"], self.db.get(jid)["attempts"]), ("queued", 0))

    def test_optional_ai_does_not_swallow_paused_as_an_optional_warning(self):
        jid = self.queued()
        self.cfg["ai_enabled"] = True
        fake_source = self.root / "fake-source.mkv"
        with patch.object(worker, "source_file", return_value=fake_source), \
                patch.object(worker, "prepare", return_value=([self.root / "vod.mp4"], {"duration": 30})), \
                patch.object(worker, "thumbnail"), patch.object(worker, "transcribe", side_effect=Paused("fixture")) as transcript:
            with self.assertRaises(Paused):
                worker.process(self.db.get(jid), self.cfg, self.db)
        self.assertIs(transcript.call_args.kwargs["db"], self.db)

    def test_direct_publish_checks_pause_before_upload_client(self):
        jid, folder, result = self.prepared()
        self.pause()
        self.cfg["dry_run"] = False
        with patch.object(worker, "YouTube") as youtube, self.assertRaises(Paused):
            worker.publish(self.db.get(jid), self.cfg, self.db, folder, result)
        youtube.assert_not_called()

    def test_thumbnail_pause_is_not_swallowed_and_uploaded_video_checkpoint_survives(self):
        jid, folder, result = self.prepared()
        self.cfg["dry_run"] = False
        self.db.retry(jid, upload=True)
        youtube = Mock()
        youtube.upload.return_value = "accepted-video"
        youtube.thumbnail.side_effect = Paused("fixture")
        with patch.object(worker, "YouTube", return_value=youtube), \
                patch.object(worker, "verify_prepared_outputs", return_value=[folder / "vod-01.mp4"]):
            self.assertTrue(worker.once(self.cfg, self.db))
        job = self.db.get(jid)
        self.assertEqual((job["state"], job["mode"], job["attempts"]), ("queued", "upload", 0))
        self.assertEqual(job["result"]["videos"][0]["id"], "accepted-video")
        self.assertEqual(job["result"]["warnings"], [])
        youtube.close.assert_called_once()

    def test_paused_processing_monitor_never_constructs_client_or_mutates_job(self):
        jid = self.uploaded()
        before = self.db.get(jid)
        self.pause()
        with patch.object(worker, "YouTube") as youtube:
            worker.monitor_processing(self.cfg, self.db)
        youtube.assert_not_called()
        self.assertEqual(self.db.get(jid), before)

    def test_processing_pause_is_not_converted_to_blocked(self):
        jid = self.uploaded()
        before = self.db.get(jid)
        youtube = Mock()
        youtube.processing.side_effect = Paused("fixture")
        with patch.object(worker, "YouTube", return_value=youtube):
            worker.monitor_processing(self.cfg, self.db)
        self.assertEqual(self.db.get(jid), before)
        youtube.close.assert_called_once()

    def test_processing_monitor_respects_bounded_valid_retry_after(self):
        jid = self.uploaded()
        self.cfg["processing_poll_seconds"] = 120
        cases = [(3600, 3600), (1, 120), (10 ** 400, 86400), (10 ** 9, 86400),
                 (None, 120), (True, 120), ("3600", 120), (-10, 120), (float("nan"), 120)]
        for remote, delay in cases:
            with self.subTest(remote=remote):
                self.db.finish(jid, "uploaded")
                youtube = Mock()
                youtube.processing.side_effect = Retry("fixture quota delay", retry_after=remote)
                with patch.object(worker, "YouTube", return_value=youtube), \
                        patch("vod.db.time.time", return_value=2_000_000_000):
                    worker.monitor_processing(self.cfg, self.db)
                self.assertEqual(self.db.get(jid)["next_at"], 2_000_000_000 + delay)
                self.assertEqual(self.db.get(jid)["state"], "processing")


if __name__ == "__main__":
    unittest.main()
