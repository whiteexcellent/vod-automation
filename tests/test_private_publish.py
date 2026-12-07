"""Private archive publishing with real durable state and fake remote services."""

import hashlib
import io
import json
import tempfile
import threading
import time
import unittest
from concurrent.futures import ThreadPoolExecutor
from pathlib import Path
from unittest.mock import Mock, patch

from PIL import Image

from vod import publishing, worker, youtube
from vod.config import DEFAULTS
from vod.db import DB
from vod.errors import Blocked, SourceNotReady
from test_youtube import CHANNEL_ID, SESSION, VIDEO_ID, Response, Transport


class PrivatePublishingTests(unittest.TestCase):
    def setUp(self):
        self.temp = tempfile.TemporaryDirectory(prefix="vod-private-publish-")
        self.addCleanup(self.temp.cleanup)
        self.root = Path(self.temp.name)
        self.cfg = dict(DEFAULTS, data_dir=str(self.root / "data"), minimum_free_gb=0,
                        dry_run=False, channel_slug="jantoo", youtube_channel_id=CHANNEL_ID,
                        youtube_made_for_kids=False, youtube_chunk_bytes=256 * 1024,
                        youtube_token=str(self.root / "unused-token.json"), privacy="public",
                        shorts_privacy="unlisted")
        self.db = DB(self.cfg["data_dir"])
        self.fixture_index = 0

    def image(self, color="navy", kind="PNG"):
        output = io.BytesIO()
        Image.new("RGB", (64, 36), color).save(output, format=kind)
        return output.getvalue()

    def profile(self, title="Yayıncının seçtiği başlık", color="navy"):
        asset = publishing.store_cover(self.cfg, self.image(color))
        profile = publishing.save(self.cfg, self.db, {"title_template": title,
                                  "thumbnail_mode": "custom", "thumbnail_asset": asset["asset_id"]})
        return profile, asset

    def prepared(self):
        self.fixture_index += 1
        jid = self.db.enqueue(f"fixture-source-{self.fixture_index}", "file", "Source title")
        folder = Path(self.cfg["data_dir"]) / "jobs" / jid
        folder.mkdir(parents=True)
        media = folder / "vod-01.mp4"
        media.write_bytes(b"tiny fake media transport bytes")
        (folder / "prepared.json").write_text(json.dumps({"parts": [{"file": media.name,
            "size": media.stat().st_size, "sha256": hashlib.sha256(media.read_bytes()).hexdigest()}]}))
        plan = publishing.resolve(self.cfg, self.db, self.db.get(jid), "Source title")
        chosen = publishing.materialize_cover(self.cfg, plan, folder)
        if chosen is None:
            chosen = "thumbnail.jpg"
            (folder / chosen).write_bytes(self.image(kind="JPEG"))
        cover = publishing.cover_record(folder, chosen)
        result = {"media": [media.name], "shorts": [], "thumbnail": chosen, "description": "Chosen description",
                  "videos": [], "warnings": [], "publication_plan": plan,
                  "publication": dict(plan, description="Chosen description", cover=cover, reviewed_at=None)}
        self.db.finish(jid, "prepared", result=result)
        return jid, folder, result

    def factory(self, http):
        return lambda cfg, db: youtube.YouTube(cfg, db, http=http)

    def due(self, jid):
        with self.db.conn() as connection:
            connection.execute("UPDATE jobs SET next_at=0 WHERE id=?", (jid,))

    @staticmethod
    def cover_response():
        return Response(200, {"items": [{"default": {"url": "https://i.ytimg.com/fixture.jpg"}}]})

    @staticmethod
    def processed_response(privacy="private"):
        status = {"uploadStatus": "processed"}
        if privacy is not None:
            status["privacyStatus"] = privacy
        return Response(200, {"items": [{"id": VIDEO_ID, "snippet": {"channelId": CHANNEL_ID},
            "status": status, "processingDetails": {"processingStatus": "succeeded"}}]})

    def uploaded(self, *, cover_applied=True):
        jid, folder, result = self.prepared()
        result["videos"] = [{"id": VIDEO_ID, "file": "vod-01.mp4", "expected_privacy": "private",
            "privacy": "private", "thumbnail": {"required": True,
            "state": "applied" if cover_applied else "pending", "sha256": result["publication"]["cover"]["sha256"]}}]
        self.db.finish(jid, "uploaded", result=result)
        return jid, folder, result

    def test_cover_retry_after_restart_reuses_video_and_frozen_profile(self):
        _, chosen = self.profile()
        jid, folder, result = self.prepared()
        self.db.retry(jid, upload=True)
        first = Transport([Response(200, headers={"Location": SESSION}), Response(308),
                           Response(201, {"id": VIDEO_ID}), Response(503, headers={"Retry-After": "600"})])
        with patch.object(worker, "YouTube", side_effect=self.factory(first)):
            worker.once(self.cfg, self.db)
        saved = self.db.get(jid)
        self.assertEqual(saved["state"], "retry")
        self.assertEqual(saved["mode"], "upload")
        self.assertEqual(saved["result"]["videos"][0]["id"], VIDEO_ID)
        self.assertEqual(saved["result"]["videos"][0]["thumbnail"]["state"], "pending")
        self.assertGreater(saved["next_at"], time.time() + 580)
        first_post = [call for call in first.calls if call[0] == "post" and call[1].endswith("/videos")]
        self.assertEqual(len(first_post), 1)
        self.assertEqual(first_post[0][2]["json"]["snippet"]["title"], "Yayıncının seçtiği başlık")
        self.assertEqual(first_post[0][2]["json"]["status"]["privacyStatus"], "private")
        self.profile("Future jobs changed", "red")
        self.db = DB(self.cfg["data_dir"])
        self.due(jid)
        second = Transport([self.cover_response()])
        with patch.object(worker, "YouTube", side_effect=self.factory(second)):
            worker.once(self.cfg, self.db)
        saved = self.db.get(jid)
        self.assertEqual(saved["state"], "uploaded")
        self.assertEqual(saved["result"]["publication"]["title"], "Yayıncının seçtiği başlık")
        self.assertEqual(saved["result"]["publication"]["thumbnail_asset"], chosen["asset_id"])
        self.assertEqual(saved["result"]["videos"][0]["thumbnail"]["state"], "applied")
        self.assertFalse(any(method == "post" and url.endswith("/videos") for method, url, _ in second.calls))
        cover_post = [call for call in second.calls if call[0] == "post"][0]
        self.assertEqual(cover_post[2]["data"], self.image())
        self.due(jid)
        processed = Transport([self.processed_response()])
        with patch.object(worker, "YouTube", side_effect=self.factory(processed)):
            worker.monitor_processing(self.cfg, self.db)
        self.assertEqual(self.db.get(jid)["state"], "completed")

    def test_permanent_cover_failure_blocks_without_discarding_remote_video(self):
        self.profile()
        jid, _, _ = self.prepared()
        self.db.retry(jid, upload=True)
        http = Transport([Response(200, headers={"Location": SESSION}), Response(308),
                          Response(201, {"id": VIDEO_ID}),
                          Response(403, {"error": {"errors": [{"reason": "forbidden"}]}})])
        with patch.object(worker, "YouTube", side_effect=self.factory(http)):
            worker.once(self.cfg, self.db)
        saved = self.db.get(jid)
        self.assertEqual(saved["state"], "blocked")
        self.assertEqual(saved["result"]["videos"][0]["id"], VIDEO_ID)
        self.assertEqual(self.db.upload(jid + ":vod-01.mp4")["video_id"], VIDEO_ID)
        self.assertEqual(saved["result"]["videos"][0]["thumbnail"]["state"], "pending")
        self.assertTrue(self.db.metadata_locked(jid))

    def test_public_or_unlisted_remote_video_cannot_complete_private_workflow(self):
        for privacy in ("public", "unlisted"):
            with self.subTest(privacy=privacy):
                jid, _, _ = self.uploaded()
                http = Transport([self.processed_response(privacy)])
                with patch.object(worker, "YouTube", side_effect=self.factory(http)):
                    worker.monitor_processing(self.cfg, self.db)
                saved = self.db.get(jid)
                self.assertEqual(saved["state"], "blocked")
                self.assertIn("gizli", saved["error"])
                self.assertEqual(saved["result"]["videos"][0]["privacy"], privacy)

    def test_missing_remote_privacy_waits_instead_of_claiming_complete(self):
        jid, _, _ = self.uploaded()
        http = Transport([self.processed_response(None)])
        with patch.object(worker, "YouTube", side_effect=self.factory(http)):
            worker.monitor_processing(self.cfg, self.db)
        self.assertEqual(self.db.get(jid)["state"], "processing")
        self.assertGreater(self.db.get(jid)["next_at"], time.time() + 100)

    def test_unconfirmed_cover_blocks_completed_video(self):
        jid, _, _ = self.uploaded(cover_applied=False)
        http = Transport([self.processed_response()])
        with patch.object(worker, "YouTube", side_effect=self.factory(http)):
            worker.monitor_processing(self.cfg, self.db)
        self.assertEqual(self.db.get(jid)["state"], "blocked")
        self.assertIn("kapak", self.db.get(jid)["error"])

    def test_legacy_upload_without_publication_snapshot_is_not_reported_complete(self):
        jid, _, result = self.uploaded()
        result.pop("publication")
        self.db.finish(jid, "uploaded", result=result)
        http = Transport()
        with patch.object(worker, "YouTube", side_effect=self.factory(http)):
            worker.monitor_processing(self.cfg, self.db)
        self.assertEqual(self.db.get(jid)["state"], "blocked")
        self.assertEqual(http.calls, [])

    def test_custom_title_and_exact_cover_survive_kick_metadata_refresh(self):
        _, chosen = self.profile("Varsayılan profil başlığı")
        source = self.root / "source.mkv"
        source.write_bytes(b"fake local video")
        url = "https://kick.com/jantoo/videos/01a1bc5a-50f0-7c46-bf5a-c23a3b1cacc1"
        jid = self.db.enqueue(url, "kick_vod", "Old queued title")
        self.db.review(jid, "Seçtiğim yayın başlığı", "İncelenen açıklama", [])
        folder = Path(self.cfg["data_dir"]) / "jobs" / jid
        folder.mkdir(parents=True)
        media = folder / "vod-01.mp4"
        media.write_bytes(b"fake prepared bytes")
        self.cfg["dry_run"] = True
        with patch("vod.kick_vod.download", return_value=(source, {"title": "Different Kick title", "url": url})), \
                patch.object(worker, "prepare", return_value=([media], {"duration": 60})), \
                patch.object(worker, "thumbnail") as generated:
            worker.once(self.cfg, self.db)
        saved = self.db.get(jid)
        self.assertEqual(saved["state"], "prepared")
        self.assertEqual(saved["title"], "Seçtiğim yayın başlığı")
        self.assertEqual(saved["result"]["description"], "İncelenen açıklama")
        self.assertEqual(saved["result"]["publication"]["thumbnail_asset"], chosen["asset_id"])
        self.assertEqual((folder / saved["result"]["thumbnail"]).read_bytes(), self.image())
        generated.assert_not_called()

    def test_local_source_decodes_queued_review_before_preparation(self):
        self.profile("Profil başlığı")
        self.cfg["dry_run"] = True
        source = self.root / "source.mkv"
        source.write_bytes(b"fake local video")
        jid = self.db.enqueue(str(source), "file", "Original source")
        self.db.review(jid, "Yerel kayıt başlığı", "Yerel kayıt açıklaması", [])
        folder = Path(self.cfg["data_dir"]) / "jobs" / jid
        folder.mkdir(parents=True)
        media = folder / "vod-01.mp4"
        media.write_bytes(b"prepared fixture")
        with patch.object(worker, "source_file", return_value=source), \
                patch.object(worker, "prepare", return_value=([media], {"duration": 60})):
            worker.once(self.cfg, self.db)
        saved = self.db.get(jid)
        self.assertEqual(saved["state"], "prepared")
        self.assertEqual(saved["result"]["publication"]["title"], "Yerel kayıt başlığı")
        self.assertEqual(saved["result"]["description"], "Yerel kayıt açıklaması")

    def test_malformed_frozen_plan_cannot_start_upload(self):
        for malformed in ([], {"version": True, "title": "Bad version", "privacy": "private"}):
            with self.subTest(plan=malformed):
                jid, folder, result = self.prepared()
                result.pop("publication")
                result["publication_plan"] = malformed
                with patch.object(worker, "YouTube") as client, self.assertRaises(Blocked):
                    worker.publish(self.db.get(jid), self.cfg, self.db, folder, result)
                client.assert_not_called()

    def test_missing_vod_part_cannot_report_completed(self):
        jid, _, result = self.uploaded()
        result["media"].append("vod-02.mp4")
        self.db.finish(jid, "uploaded", result=result)
        http = Transport()
        with patch.object(worker, "YouTube", side_effect=self.factory(http)):
            worker.monitor_processing(self.cfg, self.db)
        self.assertEqual(self.db.get(jid)["state"], "blocked")
        self.assertEqual(http.calls, [])

    def test_changed_cover_is_blocked_before_uploader_construction(self):
        self.profile()
        jid, folder, result = self.prepared()
        (folder / result["thumbnail"]).write_bytes(self.image("red"))
        with patch.object(worker, "YouTube") as client, self.assertRaises(Blocked):
            worker.publish(self.db.get(jid), self.cfg, self.db, folder, result)
        client.assert_not_called()

    def test_preupload_review_override_survives_omitted_fields_and_locks_on_initialization(self):
        _, chosen = self.profile()
        jid, _, result = self.prepared()
        self.db.review(jid, "First choice", "Description", [], thumbnail_asset=chosen["asset_id"])
        saved = self.db.review(jid, "Second choice", "Description", [])
        self.assertEqual(saved["thumbnail_asset"], chosen["asset_id"])
        saved = self.db.review(jid, "Second choice", "Description", [], thumbnail_asset=None)
        self.assertIn("thumbnail_asset", saved)
        self.assertIsNone(saved["thumbnail_asset"])
        self.assertFalse(self.db.metadata_locked(jid))
        self.db.save_upload(jid + ":vod-01.mp4", None, None, 10, "f" * 64, "initializing")
        self.assertTrue(self.db.get(jid, public=True)["metadata_locked"])
        for title, cover in (("Changed", None), ("Second choice", chosen["asset_id"])):
            with self.assertRaises(ValueError):
                self.db.review(jid, title, "Description", [], thumbnail_asset=cover)
        self.db.review(jid, "Second choice", "Description", [])

    def test_concurrent_disjoint_review_patches_preserve_every_accepted_field(self):
        _, chosen = self.profile()
        jid, _, result = self.prepared()
        result["shorts"] = ["short-01.mp4"]
        self.db.finish(jid, "prepared", result=result)
        self.db.review(jid, "Original reviewed title", "Original description", [])
        barrier = threading.Barrier(4)

        def update(fields):
            barrier.wait(timeout=10)
            return self.db.review(jid, **fields)

        changes = [{"title": "Concurrent title"}, {"description": "Concurrent description"},
                   {"approved_shorts": ["short-01.mp4"]}, {"thumbnail_asset": chosen["asset_id"]}]
        with ThreadPoolExecutor(max_workers=4) as pool:
            futures = [pool.submit(update, fields) for fields in changes]
            for future in futures:
                future.result(timeout=15)
        saved = self.db.get(jid)
        self.assertEqual(saved["review"]["title"], "Concurrent title")
        self.assertEqual(saved["review"]["description"], "Concurrent description")
        self.assertEqual(saved["review"]["approved_shorts"], ["short-01.mp4"])
        self.assertEqual(saved["review"]["thumbnail_asset"], chosen["asset_id"])
        self.assertEqual(saved["title"], "Concurrent title")

    def test_first_cover_only_review_preserves_unresolved_profile_title_inheritance(self):
        _, chosen = self.profile("Profil: {source_title}")
        jid = self.db.enqueue("pending-source", "file", "Old source title")
        saved = self.db.review(jid, thumbnail_asset=chosen["asset_id"])
        self.assertNotIn("title", saved)
        self.assertNotIn("description", saved)
        job = self.db.get(jid)
        self.assertEqual(job["title"], "Old source title")
        resolved = publishing.resolve(self.cfg, self.db, job, "New source title")
        self.assertEqual(resolved["title"], "Profil: New source title")
        self.assertEqual(resolved["thumbnail_asset"], chosen["asset_id"])

    def test_cover_only_review_preserves_prepared_publication_title_and_description(self):
        _, chosen = self.profile("Prepared profile title")
        jid, folder, result = self.prepared()
        self.assertNotEqual(self.db.get(jid)["title"], result["publication"]["title"])
        saved = self.db.review(jid, thumbnail_asset=chosen["asset_id"])
        self.assertNotIn("title", saved)
        self.assertNotIn("description", saved)
        frozen = worker._publication(self.db.get(jid), self.cfg, self.db, folder, result,
                                     [folder / "vod-01.mp4"])
        self.assertEqual(frozen["title"], "Prepared profile title")
        self.assertEqual(frozen["description"], "Chosen description")

    def test_locked_shorts_only_review_needs_no_metadata_defaults(self):
        self.profile("Frozen title")
        jid, _, result = self.uploaded()
        result["shorts"] = ["short-01.mp4"]
        self.db.finish(jid, "blocked", result=result)
        saved = self.db.review(jid, approved_shorts=["short-01.mp4"])
        self.assertNotIn("title", saved)
        self.assertNotIn("description", saved)
        self.assertEqual(saved["approved_shorts"], ["short-01.mp4"])
        with self.assertRaisesRegex(ValueError, "Yükleme başlamış"):
            self.db.review(jid, title="Changed title")

    def test_queued_metadata_can_be_selected_before_processing_starts(self):
        _, chosen = self.profile()
        jid = self.db.enqueue("queued-source", "file", "Original")
        self.db.review(jid, "Before download", "Chosen description", [], thumbnail_asset=chosen["asset_id"])
        self.assertEqual(self.db.get(jid)["state"], "queued")
        self.assertEqual(self.db.get(jid)["review"]["thumbnail_asset"], chosen["asset_id"])
        self.db.claim()
        with self.assertRaisesRegex(ValueError, "şu anda"):
            self.db.review(jid, "Changed while running", "", [])

    def test_source_finalization_wait_retries_without_spending_attempts(self):
        self.profile()
        self.cfg.update(dry_run=True, max_attempts=1)
        source = self.root / "source.mkv"
        source.write_bytes(b"fake video")
        url = "https://kick.com/jantoo/videos/01a1bc5a-50f0-7c46-bf5a-c23a3b1cacc1"
        jid = self.db.enqueue(url, "kick_vod", "Pending VOD")
        with patch("vod.kick_vod.download", side_effect=SourceNotReady()) as download, \
                patch.object(worker, "prepare") as prepare, patch("vod.db.time.time", return_value=1000):
            worker.once(self.cfg, self.db)
            self.assertFalse(worker.once(self.cfg, self.db))
            self.assertEqual(download.call_count, 1)
            prepare.assert_not_called()
        waiting = self.db.get(jid)
        self.assertEqual((waiting["state"], waiting["stage"], waiting["attempts"], waiting["next_at"]),
                         ("retry", "waiting_source", 0, 1300))
        folder = Path(self.cfg["data_dir"]) / "jobs" / jid
        media = folder / "vod-01.mp4"
        media.write_bytes(b"prepared fixture")
        with patch("vod.kick_vod.download", return_value=(source, {"title": "Ready VOD", "url": url})), \
                patch.object(worker, "prepare", return_value=([media], {"duration": 60})), \
                patch("vod.db.time.time", return_value=1301):
            worker.once(self.cfg, self.db)
        self.assertEqual(self.db.get(jid)["state"], "prepared")
        self.assertEqual(self.db.get(jid)["attempts"], 1)

    def test_source_wait_delay_is_bounded_and_keeps_existing_result_and_mode(self):
        jid = self.db.enqueue("waiting", "file", "Waiting")
        original = {"publication_plan": {"title": "keep"}}
        self.db.progress(jid, "source", original)
        self.db.claim()
        with patch("vod.db.time.time", return_value=1000):
            self.db.defer_source(jid, "not ready", 10**400)
        saved = self.db.get(jid)
        self.assertEqual(saved["next_at"], 87400)
        self.assertEqual(saved["result"], original)
        self.assertEqual((saved["mode"], saved["attempts"]), ("prepare", 0))

    def test_unset_made_for_kids_and_handle_mismatch_block_before_video_upload(self):
        self.profile()
        jid, folder, result = self.prepared()
        result.pop("publication")
        with patch.object(worker, "YouTube") as client, \
                self.assertRaisesRegex(Blocked, "kitle"):
            worker.publish(self.db.get(jid), dict(self.cfg, youtube_made_for_kids=None), self.db, folder, result)
        client.assert_not_called()

        jid2, _, _ = self.prepared()
        self.db.retry(jid2, upload=True)
        wrong_handle = Transport(handle_channel="UC_WRONG_HANDLE")
        with patch.object(worker, "YouTube", side_effect=self.factory(wrong_handle)):
            worker.once(dict(self.cfg, youtube_channel_handle="@imjanto"), self.db)
        saved = self.db.get(jid2)
        self.assertEqual(saved["state"], "blocked")
        self.assertFalse(any(method == "post" for method, _, _ in wrong_handle.calls))

    def test_blocked_thumbnail_retry_reuses_same_video_id_and_tracks_all_stages(self):
        self.profile("Uzun başlık " + "A" * 95)
        jid, _, _ = self.prepared()
        self.db.retry(jid, upload=True)
        first = Transport([
            Response(200, headers={"Location": SESSION}),
            Response(308),
            Response(201, {"id": VIDEO_ID}),
            Response(403, {"error": {"errors": [{"reason": "forbidden"}]}}),
        ])
        with patch.object(worker, "YouTube", side_effect=self.factory(first)):
            worker.once(dict(self.cfg, youtube_channel_handle="@imjanto"), self.db)
        blocked = self.db.get(jid)
        self.assertEqual(blocked["state"], "blocked")
        self.assertEqual(blocked["stage"], "thumbnail_upload")
        self.assertEqual(blocked["result"]["videos"][0]["id"], VIDEO_ID)
        self.assertEqual(blocked["result"]["videos"][0]["expected_privacy"], "private")
        self.assertEqual(blocked["result"]["videos"][0]["privacy"], "private")
        self.assertEqual(blocked["result"]["videos"][0]["thumbnail"]["state"], "pending")

        # Operator fixes channel verification and retries WITHOUT creating a second video
        self.db.retry(jid)
        second = Transport([self.cover_response()])
        with patch.object(worker, "YouTube", side_effect=self.factory(second)):
            worker.once(dict(self.cfg, youtube_channel_handle="@imjanto"), self.db)
        uploaded = self.db.get(jid)
        self.assertEqual(uploaded["state"], "uploaded")
        self.assertEqual(uploaded["stage"], "thumbnail_uploaded")
        self.assertEqual(uploaded["result"]["videos"][0]["id"], VIDEO_ID)
        self.assertEqual(uploaded["result"]["videos"][0]["thumbnail"]["state"], "applied")
        self.assertEqual(uploaded["result"]["videos"][0]["thumbnail"]["mime"], "image/png")
        self.assertFalse(any(method == "post" and url.endswith("/videos") for method, url, _ in second.calls))
        self.assertFalse(any(method == "put" for method, _, _ in second.calls))

        self.due(jid)
        progress_resp = Response(200, {"items": [{"id": VIDEO_ID, "snippet": {"channelId": CHANNEL_ID},
            "status": {"uploadStatus": "uploaded", "privacyStatus": "private"},
            "processingDetails": {"processingStatus": "processing",
                                  "processingProgress": {"partsTotal": "10", "partsProcessed": "4"}}}]})
        with patch.object(worker, "YouTube", side_effect=self.factory(Transport([progress_resp]))):
            worker.monitor_processing(self.cfg, self.db)
        processing = self.db.get(jid)
        self.assertEqual(processing["state"], "processing")
        self.assertEqual(processing["result"]["videos"][0]["status"], "processing")
        self.assertEqual(processing["result"]["videos"][0]["progress_percent"], 40.0)

        self.due(jid)
        with patch.object(worker, "YouTube", side_effect=self.factory(Transport([self.processed_response()]))):
            worker.monitor_processing(self.cfg, self.db)
        completed = self.db.get(jid)
        self.assertEqual(completed["state"], "completed")
        self.assertEqual(completed["result"]["videos"][0]["status"], "processed")
        self.assertEqual(completed["result"]["videos"][0]["privacy"], "private")
        self.assertNotIn("progress_percent", completed["result"]["videos"][0])


if __name__ == "__main__":
    unittest.main()
