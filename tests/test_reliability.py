"""Regressions for storage waits, immutable jobs and uncommitted media outputs."""

import errno
import json
import os
import shutil
import tempfile
import unittest
from pathlib import Path
from types import SimpleNamespace
from unittest.mock import patch

from PIL import Image

from vod import media, worker
from vod.config import DEFAULTS
from vod.db import DB
from vod.errors import Blocked, WaitingForSpace


class StorageAndWorkerTests(unittest.TestCase):
    def setUp(self):
        self.temp = tempfile.TemporaryDirectory(prefix="vod-reliable-")
        self.root = Path(self.temp.name)
        self.cfg = dict(DEFAULTS, data_dir=str(self.root / "data"), minimum_free_gb=0,
                        channel_slug="new-channel", max_attempts=1)
        self.db = DB(self.cfg["data_dir"])

    def tearDown(self):
        self.temp.cleanup()

    def test_capacity_wait_preserves_upload_and_resumes_without_spending_attempts(self):
        jid = self.db.enqueue("recording", "file", "Prepared recording")
        result = {"media": ["vod-01.mp4"], "videos": [{"id": "already-uploaded"}]}
        self.db.finish(jid, "prepared", result=result)
        self.db.retry(jid, upload=True)
        error = WaitingForSpace(200_000_000, 100_000_000, reserve_bytes=50_000_000)
        with patch.object(worker, "process", side_effect=error):
            self.assertTrue(worker.once(self.cfg, self.db))
        job = self.db.get(jid)
        self.assertEqual((job["state"], job["mode"], job["attempts"]), ("waiting_space", "upload", 0))
        self.assertEqual(job["result"], result)
        self.assertEqual(job["wait_info"]["required_bytes"], 200_000_000)
        first_check = job["next_at"] + 1
        self.db.resume_space(199_999_999, now=first_check)
        self.assertEqual(self.db.get(jid)["state"], "waiting_space")
        next_check = self.db.get(jid)["next_at"] + 1
        self.db.resume_space(200_000_000, now=next_check)
        resumed = self.db.get(jid)
        self.assertEqual((resumed["state"], resumed["mode"], resumed["attempts"]), ("queued", "upload", 0))
        self.assertEqual(resumed["result"], result)

    def test_space_check_includes_reserve_and_exposes_safe_numeric_context(self):
        with patch.object(media.shutil, "disk_usage", return_value=SimpleNamespace(free=1_100_000_000)):
            with self.assertRaises(WaitingForSpace) as raised:
                media.check_space(self.root, 200_000_000, 1)
        error = raised.exception
        self.assertEqual(error.required_bytes, 1_200_000_000)
        self.assertEqual(error.reserve_bytes, 1_000_000_000)
        self.assertEqual(error.free_bytes, 1_100_000_000)
        self.assertNotIn(str(self.root), str(error))

    def test_proven_disk_full_waits_but_other_io_failure_stays_blocked(self):
        self.cfg["minimum_free_gb"] = 1
        jid = self.db.enqueue("first-source", "file", "Disk full recording")
        with patch.object(worker, "process", side_effect=OSError(errno.ENOSPC, "disk full")), \
                patch.object(media.shutil, "disk_usage", return_value=SimpleNamespace(free=0)):
            worker.once(self.cfg, self.db)
        waiting = self.db.get(jid)
        self.assertEqual((waiting["state"], waiting["attempts"]), ("waiting_space", 0))
        self.assertEqual(waiting["wait_info"]["reserve_bytes"], 1_000_000_000)
        self.assertGreater(waiting["wait_info"]["required_bytes"], 1_000_000_000)
        other = self.db.enqueue("second-source", "file", "Failed device")
        with patch.object(worker, "process", side_effect=OSError(errno.EIO, "unrelated I/O failure")):
            worker.once(self.cfg, self.db)
        self.assertEqual(self.db.get(other)["state"], "blocked")

    def test_ffmpeg_disk_full_is_classified_without_hiding_decode_errors(self):
        def failed(message):
            def invoke(*args, stderr, **kwargs):
                stderr.write(message.encode())
                return SimpleNamespace(returncode=1, stdout=b"")
            return invoke
        with patch.object(media.subprocess, "run", side_effect=failed("av_interleaved_write_frame(): No space left on device")), \
                patch.object(media.shutil, "disk_usage", return_value=SimpleNamespace(free=0)):
            with self.assertRaises(WaitingForSpace):
                media.run("ffmpeg", "-i", "input.mkv", self.root / "output.mp4")
        with patch.object(media.subprocess, "run", side_effect=failed("Error while decoding stream: Invalid data")):
            with self.assertRaises(Blocked) as raised:
                media.run("ffmpeg", "-i", "input.mkv", self.root / "output.mp4")
        self.assertNotIsInstance(raised.exception, WaitingForSpace)

    def test_optional_ai_does_not_swallow_a_storage_wait(self):
        source = self.root / "input.mkv"
        source.write_bytes(b"source-placeholder")
        jid = self.db.enqueue_file(source, "AI recording")
        self.cfg["ai_enabled"] = True
        error = WaitingForSpace(200, 100)
        with patch.object(worker, "prepare", return_value=([self.root / "vod.mp4"], {"duration": 30})), \
                patch.object(worker, "thumbnail"), patch.object(worker, "transcribe", side_effect=error):
            with self.assertRaises(WaitingForSpace):
                worker.process(self.db.get(jid), self.cfg, self.db)

    def test_accepted_vod_keeps_original_channel_when_ui_target_changes(self):
        source = self.root / "download.mkv"
        source.write_bytes(b"source-placeholder")
        url = "https://kick.com/jantoo/videos/01a1bc5a-50f0-7c46-bf5a-c23a3b1cacc1"
        jid = self.db.enqueue(url, "kick_vod", "Queued before settings changed")
        observed = []
        def download(cfg, job, folder, progress=None):
            observed.append(cfg["channel_slug"])
            self.cfg["channel_slug"] = "changed-again"
            self.cfg["dry_run"] = False
            return source, {"url": url, "title": "Original title", "channel_slug": "jantoo"}
        with patch("vod.kick_vod.download", side_effect=download), \
                patch.object(worker, "prepare", return_value=([self.root / "vod.mp4"], {"duration": 30})), \
                patch.object(worker, "thumbnail", side_effect=lambda src, target, title: Image.new("RGB", (32, 18), "navy").save(target)), \
                patch.object(worker, "publish", side_effect=AssertionError("Snapshot must retain dry-run")):
            state, result = worker.process(self.db.get(jid), self.cfg, self.db)
        self.assertEqual(state, "prepared")
        self.assertEqual(observed, ["jantoo"])
        self.assertIn("Yayıncı: jantoo", result["description"])
        self.assertNotIn("changed-again", result["description"])

    def test_atomic_json_does_not_touch_preexisting_predictable_temp(self):
        target = self.root / "state.json"
        old_temp = self.root / "state.json.tmp"
        old_temp.write_bytes(b"unrelated-existing-file")
        media.atomic_json(target, {"ok": True})
        self.assertEqual(json.loads(target.read_text()), {"ok": True})
        self.assertEqual(old_temp.read_bytes(), b"unrelated-existing-file")
        self.assertEqual(list(self.root.glob("state.json.*.tmp")), [])


@unittest.skipUnless(shutil.which("ffmpeg") and shutil.which("ffprobe"), "FFmpeg not installed")
class PreparedOutputTests(unittest.TestCase):
    @classmethod
    def setUpClass(cls):
        cls.temp = tempfile.TemporaryDirectory(prefix="vod-output-integrity-")
        cls.root = Path(cls.temp.name)
        cls.source = cls.root / "source.mkv"
        media.run("ffmpeg", "-nostdin", "-loglevel", "error", "-y", "-f", "lavfi", "-i",
                  "testsrc2=size=320x180:rate=30", "-t", "1", "-c:v", "libx264", "-threads", "1", cls.source)

    @classmethod
    def tearDownClass(cls):
        cls.temp.cleanup()

    def upload_job(self, name, with_short=False):
        cfg = dict(DEFAULTS, data_dir=str(self.root / name / "data"), minimum_free_gb=0,
                   dry_run=False, upload_shorts=with_short, shorts_width=180, shorts_height=320,
                   ffmpeg_threads=1)
        db = DB(cfg["data_dir"])
        jid = db.enqueue_file(self.source, "Prepared recording")
        folder = Path(cfg["data_dir"]) / "jobs" / jid
        paths, _ = media.prepare(self.source, folder, cfg)
        short_paths = []
        if with_short:
            from vod.ai import shorts
            short_paths = shorts(self.source, folder, [], [{"start": 0, "end": 1}], cfg)
        result = {"media": [path.name for path in paths], "shorts": [path.name for path in short_paths],
                  "description": "Test recording", "videos": [], "warnings": []}
        db.finish(jid, "prepared", result=result)
        if with_short:
            db.review(jid, "Prepared recording", "Test recording", result["shorts"])
        return cfg, db, jid, folder, result

    @staticmethod
    def corrupt_without_metadata_change(path):
        before = path.stat()
        data = bytearray(path.read_bytes())
        data[data.index(b"mdat") + 16] ^= 1
        path.write_bytes(data)
        os.utime(path, ns=(before.st_atime_ns, before.st_mtime_ns))

    def test_corruption_before_first_vod_upload_blocks_before_network(self):
        cfg, db, jid, folder, result = self.upload_job("preupload-vod")
        self.corrupt_without_metadata_change(folder / result["media"][0])
        with patch.object(worker, "YouTube") as client:
            with self.assertRaisesRegex(Blocked, "checksum"):
                worker.publish(db.get(jid), cfg, db, folder, result)
            client.assert_not_called()

    def test_selected_short_corruption_blocks_before_any_video_upload(self):
        cfg, db, jid, folder, result = self.upload_job("preupload-short", with_short=True)
        self.corrupt_without_metadata_change(folder / result["shorts"][0])
        with patch.object(worker, "YouTube") as client:
            with self.assertRaisesRegex(Blocked, "checksum"):
                worker.publish(db.get(jid), cfg, db, folder, result)
            client.assert_not_called()

    def test_missing_commit_manifest_blocks_before_upload_client(self):
        cfg, db, jid, folder, result = self.upload_job("preupload-no-manifest")
        (folder / "prepared.json").unlink()
        with patch.object(worker, "YouTube") as client:
            with self.assertRaisesRegex(Blocked, "manifest"):
                worker.publish(db.get(jid), cfg, db, folder, result)
            client.assert_not_called()

    def test_orphan_final_output_is_never_overwritten(self):
        folder = self.root / "orphan"
        folder.mkdir()
        existing = folder / "vod-01.mp4"
        existing.write_bytes(b"previous-uncommitted-recording")
        with self.assertRaisesRegex(Blocked, "Uncommitted"):
            media.prepare(self.source, folder, {"minimum_free_gb": 0})
        self.assertEqual(existing.read_bytes(), b"previous-uncommitted-recording")

    def test_missing_final_commit_stops_retry_without_reencoding_bytes(self):
        folder = self.root / "commit-failed"
        original = media.atomic_json
        def fail_commit(path, value):
            if Path(path).name == "prepared.json":
                raise OSError(errno.EIO, "simulated commit interruption")
            return original(path, value)
        with patch.object(media, "atomic_json", side_effect=fail_commit), self.assertRaises(OSError):
            media.prepare(self.source, folder, {"minimum_free_gb": 0})
        output = folder / "vod-01.mp4"
        self.assertTrue(output.is_file())
        checksum, timestamp = media.sha256(output), output.stat().st_mtime_ns
        with self.assertRaisesRegex(Blocked, "Uncommitted"):
            media.prepare(self.source, folder, {"minimum_free_gb": 0})
        self.assertEqual((media.sha256(output), output.stat().st_mtime_ns), (checksum, timestamp))

    def test_same_size_same_timestamp_mutation_is_rejected_by_checksum(self):
        folder = self.root / "mutated"
        paths, _ = media.prepare(self.source, folder, {"minimum_free_gb": 0})
        output = paths[0]
        before = output.stat()
        data = bytearray(output.read_bytes())
        payload = data.index(b"mdat") + 16
        data[payload] ^= 1
        output.write_bytes(data)
        os.utime(output, ns=(before.st_atime_ns, before.st_mtime_ns))
        # Container metadata alone still looks like the same video.
        self.assertEqual(media.probe(output)["width"], 320)
        with self.assertRaisesRegex(Blocked, "checksum"):
            media.prepare(self.source, folder, {"minimum_free_gb": 0})

    def test_prepare_enospc_cleans_temp_dir_before_measuring_wait_space(self):
        folder = self.root / "enospc-prepare"
        folder.mkdir()
        source_size = self.source.stat().st_size
        free_state = {"bytes": source_size * 2 + 5_000_000_000}

        def fake_disk_usage(path):
            return SimpleNamespace(free=free_state["bytes"])

        def simulate_ffmpeg_enospc(*args, **kwargs):
            if Path(args[0]).name.lower().startswith("ffprobe"):
                return media.run.__wrapped__(*args, **kwargs) if hasattr(media.run, "__wrapped__") else ""
            out = Path(args[-1])
            out.write_bytes(b"x" * 1000)
            free_state["bytes"] = 0
            raise WaitingForSpace(1_024_000, 0, reserve_bytes=0)

        probe_data = media.probe(self.source)
        with patch.object(media, "probe", return_value=probe_data), \
                patch.object(media, "run", side_effect=simulate_ffmpeg_enospc), \
                patch.object(media.shutil, "disk_usage", side_effect=fake_disk_usage):
            def restore_and_raise(*a, **kw):
                out = Path(a[-1])
                out.write_bytes(b"x" * 1000)
                free_state["bytes"] = 0
                raise WaitingForSpace(1_024_000, 0, reserve_bytes=0)
            # Simulate temp cleanup freeing space once TemporaryDirectory exits
            orig_td = tempfile.TemporaryDirectory
            class TrackingTD(orig_td):
                def __exit__(self, *exc):
                    super().__exit__(*exc)
                    free_state["bytes"] = source_size * 2 + 5_000_000_000
            with patch.object(media.tempfile, "TemporaryDirectory", TrackingTD):
                with self.assertRaises(WaitingForSpace) as caught:
                    media.prepare(self.source, folder, {"minimum_free_gb": 5})
        self.assertEqual(list(folder.glob("prepare-*")), [])
        self.assertGreater(caught.exception.free_bytes, 5_000_000_000)
        self.assertGreater(caught.exception.required_bytes, caught.exception.free_bytes)

    def test_prepare_stream_copy_reserves_single_copy_without_excess_overhead(self):
        folder = self.root / "lean-reserve"
        source_size = self.source.stat().st_size
        # Fits 1.05x + reserve, would have failed under old 1.15x margin
        tight_free = int(source_size * 1.08)
        with patch.object(media.shutil, "disk_usage", return_value=SimpleNamespace(free=tight_free)):
            paths, details = media.prepare(self.source, folder, {"minimum_free_gb": 0})
        self.assertEqual(details["quality"]["mode"], "copy")
        self.assertTrue(paths[0].is_file())


if __name__ == "__main__":
    unittest.main()
