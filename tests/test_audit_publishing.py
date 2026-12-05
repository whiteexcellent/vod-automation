"""Independent publishing audit regressions; local SQLite and fake HTTP only."""

import hashlib
import json
import tempfile
import unittest
from pathlib import Path
from unittest.mock import patch

from PIL import Image

from vod import publishing, worker, youtube
from vod.config import DEFAULTS
from vod.db import DB
from vod.errors import Blocked, Retry
import test_youtube as protocol


class PublishingAuditTests(unittest.TestCase):
    def setUp(self):
        temporary = tempfile.TemporaryDirectory(prefix="vod-audit-publish-")
        self.addCleanup(temporary.cleanup)
        self.root = Path(temporary.name)
        self.cfg = dict(DEFAULTS, data_dir=str(self.root / "data"), minimum_free_gb=0,
                        dry_run=False, automation_paused=False,
                        youtube_channel_id=protocol.CHANNEL_ID,
                        youtube_made_for_kids=False, youtube_chunk_bytes=256 * 1024,
                        youtube_token=str(self.root / "unused-token.json"), upload_shorts=True)
        self.db = DB(self.cfg["data_dir"])

    @staticmethod
    def record(path):
        return {"file": path.name, "size": path.stat().st_size,
                "sha256": hashlib.sha256(path.read_bytes()).hexdigest()}

    def prepared(self):
        jid = self.db.enqueue("audit-fixture", "file", "Frozen title")
        folder = Path(self.cfg["data_dir"]) / "jobs" / jid
        folder.mkdir(parents=True)
        video = folder / "vod-01.mp4"
        video.write_bytes(b"tiny verified VOD fixture")
        (folder / "prepared.json").write_text(json.dumps({"parts": [self.record(video)]}))
        Image.new("RGB", (64, 36), "navy").save(folder / "thumbnail.jpg")
        short = folder / "short-01.mp4"
        short.write_bytes(b"tiny verified Short fixture")
        subtitle = folder / "short-01.ass"
        script = "[Script Info]\nTitle: audit fixture\n"
        subtitle.write_text(script, encoding="utf-8-sig")
        manifest = dict(self.record(short), subtitle=self.record(subtitle), signature={
            "version": 3, "source": {"path": "audit-fixture", "size": 1, "mtime_ns": 1,
                                     "sha256": hashlib.sha256(b"s").hexdigest()},
            "start": 0, "end": 1, "width": 180, "height": 320, "audio_stream_index": 0,
            "subtitle_sha256": hashlib.sha256(script.encode()).hexdigest()})
        (folder / "short-01.json").write_text(json.dumps(manifest))
        plan = publishing.resolve(self.cfg, self.db, self.db.get(jid), "Frozen title")
        result = {"media": [video.name], "shorts": [short.name], "thumbnail": "thumbnail.jpg",
                  "description": "Frozen description", "videos": [], "warnings": [],
                  "publication_plan": plan,
                  "publication": dict(plan, description="Frozen description",
                                      cover=publishing.cover_record(folder, "thumbnail.jpg"))}
        self.db.finish(jid, "prepared", result=result)
        return jid, folder

    def upload_once(self, jid, responses):
        http = protocol.Transport(responses)
        self.db.retry(jid, upload=True)
        with patch.object(worker, "YouTube", side_effect=lambda cfg, db: youtube.YouTube(cfg, db, http=http)):
            self.assertTrue(worker.once(self.cfg, self.db))
        self.assertEqual(self.db.get(jid)["state"], "uploaded")
        return http

    def uploaded_vod(self):
        jid, folder = self.prepared()
        self.upload_once(jid, [protocol.Response(200, headers={"Location": protocol.SESSION}),
                             protocol.Response(308),
                             protocol.Response(201, {"id": protocol.VIDEO_ID}),
                             protocol.Response(200, {"items": [{"default": {"url": "https://i.ytimg.com/fixture.jpg"}}]})])
        with self.db.conn() as connection:
            connection.execute("UPDATE jobs SET next_at=0 WHERE id=?", (jid,))
        return jid, folder

    def assert_stale_poll_preserves_append(self, outcome):
        """A real allowed uploaded→queued→running→uploaded cycle defeats the state guard."""
        jid, _ = self.uploaded_vod()
        audit = self
        appended_id = "auditShort1"
        committed = []

        class SlowMonitor:
            def __init__(self, cfg, db):
                pass

            def processing(self, video_id):
                audit.assertEqual(video_id, protocol.VIDEO_ID)
                # This callback deterministically schedules the same interleaving
                # as the HTTP poll thread waiting while the worker uploads a Short.
                audit.db.review(jid, approved_shorts=["short-01.mp4"])
                appended = audit.upload_once(jid, [
                    protocol.Response(200, headers={"Location": protocol.SESSION + "-short"}),
                    protocol.Response(308), protocol.Response(201, {"id": appended_id})])
                audit.assertEqual(len([call for call in appended.calls
                                       if call[0] == "post" and call[1].endswith("/videos")]), 1)
                audit.assertEqual(len(audit.db.get(jid)["result"]["videos"]), 2)
                committed.append(audit.db.get(jid))
                if outcome == "retry":
                    raise Retry("Old poll response needs retry", retry_after=600)
                if outcome == "blocked":
                    raise Blocked("Old poll response was rejected")
                return {"state": "processed", "privacy": "private"}

            def close(self):
                pass

        with patch.object(worker, "YouTube", SlowMonitor):
            worker.monitor_processing(self.cfg, self.db)
        saved = self.db.get(jid)
        self.assertEqual(self.db.upload(jid + ":short-01.mp4")["video_id"], appended_id)
        self.assertEqual({v["id"] for v in saved["result"]["videos"]},
                         {protocol.VIDEO_ID, appended_id},
                         "Stale poll erased the newly uploaded Short's durable result")
        self.assertNotEqual(saved["state"], "completed",
                            "The new Short's processing and privacy have never been checked")
        self.assertEqual(saved, committed[0], "Stale poll changed a newer result/state/retry schedule")

    def test_stale_processing_poll_cannot_drop_a_concurrently_uploaded_short(self):
        self.assert_stale_poll_preserves_append("processed")

    def test_stale_retry_poll_cannot_drop_a_concurrently_uploaded_short(self):
        self.assert_stale_poll_preserves_append("retry")

    def test_stale_blocked_poll_cannot_drop_a_concurrently_uploaded_short(self):
        self.assert_stale_poll_preserves_append("blocked")

    def test_current_poll_accepts_noncanonical_stored_json_without_exposing_snapshot(self):
        jid, _ = self.uploaded_vod()
        with self.db.conn() as connection:
            connection.execute("UPDATE jobs SET result=? WHERE id=?",
                               (json.dumps(self.db.get(jid)["result"], indent=2), jid))
        self.assertNotIn("_processing_snapshot", self.db.get(jid, public=True))
        self.assertNotIn("_processing_snapshot", self.db.list()[0])
        response = protocol.Response(200, {"items": [{"id": protocol.VIDEO_ID,
            "snippet": {"channelId": protocol.CHANNEL_ID},
            "status": {"uploadStatus": "processed", "privacyStatus": "private"},
            "processingDetails": {"processingStatus": "succeeded"}}]})
        http = protocol.Transport([response])
        with patch.object(worker, "YouTube", side_effect=lambda cfg, db: youtube.YouTube(cfg, db, http=http)):
            worker.monitor_processing(self.cfg, self.db)
        self.assertEqual(self.db.get(jid)["state"], "completed")


if __name__ == "__main__":
    unittest.main()
