"""Short cache/checkpoint integrity without model downloads or real accounts."""

import errno
import hashlib
import json
import os
import tempfile
import unittest
from pathlib import Path
from unittest.mock import patch

from vod import ai, media
from vod.errors import Blocked


class ShortIntegrityTests(unittest.TestCase):
    def setUp(self):
        self.temp = tempfile.TemporaryDirectory(prefix="vod-short-integrity-")
        # Windows TEMP may use an 8.3 alias; the application resolves local
        # paths before probing. Keep fixture paths and expected cwd canonical.
        self.root = Path(self.temp.name).resolve()
        self.source = self.root / "source.mkv"
        self.source.write_bytes(b"original-source-recording")
        self.folder = self.root / "Zulak's Türkçe folder"
        self.cfg = {"shorts_width": 180, "shorts_height": 320, "minimum_free_gb": 0}
        self.segments = [{"start": 0, "end": 1, "text": "Polis geliyor!", "words": []}]
        self.clips = [{"start": 0, "end": 1}]
        self.render_calls = []

    def tearDown(self):
        self.temp.cleanup()

    def fake_probe(self, path):
        if Path(path) == self.source:
            return {"duration": 30, "audio": False, "audio_streams": 0, "width": 320, "height": 180}
        return {"duration": 1, "width": 180, "height": 320}

    def fake_run(self, *args, **kwargs):
        self.render_calls.append((args, kwargs))
        Path(args[-1]).write_bytes(b"rendered-short-video-bytes")

    def render(self):
        with patch.object(ai, "probe", side_effect=self.fake_probe), \
                patch.object(ai, "run", side_effect=self.fake_run):
            return ai.shorts(self.source, self.folder, self.segments, self.clips, self.cfg)

    def manifest(self):
        return json.loads((self.folder / "short-01.json").read_text(encoding="utf-8"))

    def mutate_preserving_stat(self, path):
        before = path.stat()
        data = bytearray(path.read_bytes())
        data[-1] ^= 1
        path.write_bytes(data)
        os.utime(path, ns=(before.st_atime_ns, before.st_mtime_ns))

    def test_new_manifest_binds_source_video_and_subtitle_and_reuses_bytes(self):
        files = self.render()
        saved = self.manifest()
        self.assertEqual(saved["signature"]["source"]["sha256"], media.sha256(self.source))
        self.assertEqual(saved["sha256"], media.sha256(files[0]))
        subtitle = self.folder / "short-01.ass"
        self.assertEqual(saved["subtitle"]["sha256"], media.sha256(subtitle))
        self.assertEqual(ai.verify_short_outputs(self.folder, [files[0].name]), files)
        before = files[0].stat()
        self.assertEqual(self.render(), files)
        self.assertEqual(len(self.render_calls), 1)
        self.assertEqual(files[0].stat().st_mtime_ns, before.st_mtime_ns)
        args, kwargs = self.render_calls[0]
        filters = args[args.index("-filter_complex") + 1]
        self.assertIn("ass=filename=short-01.ass", filters)
        self.assertNotIn(str(self.folder), filters)
        self.assertEqual(Path(kwargs["cwd"]).parent, self.folder)
        self.assertEqual(list(self.folder.glob("short-work-*")), [])

    def test_same_size_same_timestamp_video_and_ass_changes_are_detected(self):
        self.render()
        for name in ("short-01.mp4", "short-01.ass"):
            with self.subTest(file=name):
                path = self.folder / name
                before = path.read_bytes()
                self.mutate_preserving_stat(path)
                with self.assertRaisesRegex(Blocked, "checksum"):
                    ai.verify_short_outputs(self.folder, ["short-01.mp4"])
                with self.assertRaisesRegex(Blocked, "checksum"):
                    self.render()
                path.write_bytes(before)
        self.assertEqual(len(self.render_calls), 1)

    def test_source_change_with_preserved_size_and_timestamp_invalidates_cache(self):
        files = self.render()
        original = files[0].read_bytes()
        self.mutate_preserving_stat(self.source)
        with self.assertRaisesRegex(Blocked, "source or settings changed"):
            self.render()
        self.assertEqual(files[0].read_bytes(), original)
        self.assertEqual(len(self.render_calls), 1)

    def test_source_change_during_render_commits_no_final_outputs(self):
        def changed(*args, **kwargs):
            self.fake_run(*args, **kwargs)
            self.mutate_preserving_stat(self.source)
        with patch.object(ai, "probe", side_effect=self.fake_probe), \
                patch.object(ai, "run", side_effect=changed), \
                self.assertRaisesRegex(Blocked, "Recording changed during"):
            ai.shorts(self.source, self.folder, self.segments, self.clips, self.cfg)
        self.assertEqual(list(self.folder.glob("short-*")), [])

    def test_orphan_video_or_subtitle_without_commit_is_preserved(self):
        self.folder.mkdir()
        for name in ("short-01.mp4", "short-01.ass"):
            with self.subTest(file=name):
                output = self.folder / name
                output.write_bytes(b"uncommitted-output-must-survive")
                before = output.stat()
                with self.assertRaisesRegex(Blocked, "Uncommitted Short"):
                    self.render()
                self.assertEqual(output.read_bytes(), b"uncommitted-output-must-survive")
                self.assertEqual(output.stat().st_mtime_ns, before.st_mtime_ns)
                output.unlink()
        self.assertEqual(self.render_calls, [])

    def test_interrupted_manifest_commit_is_not_overwritten_on_retry(self):
        commit = ai._commit_short_file
        def interrupted(source, target):
            if target.name == "short-01.json":
                raise OSError(errno.EIO, "simulated manifest commit interruption")
            commit(source, target)
        with patch.object(ai, "_commit_short_file", side_effect=interrupted), self.assertRaises(OSError):
            self.render()
        video, subtitle = self.folder / "short-01.mp4", self.folder / "short-01.ass"
        snapshots = [(path, path.read_bytes(), path.stat().st_mtime_ns) for path in (video, subtitle)]
        self.assertFalse((self.folder / "short-01.json").exists())
        with self.assertRaisesRegex(Blocked, "Uncommitted Short"):
            self.render()
        for path, data, timestamp in snapshots:
            self.assertEqual((path.read_bytes(), path.stat().st_mtime_ns), (data, timestamp))
        self.assertEqual(len(self.render_calls), 1)

    def test_final_appearing_during_render_is_not_overwritten(self):
        original_run = self.fake_run
        def collision(*args, **kwargs):
            original_run(*args, **kwargs)
            (self.folder / "short-01.mp4").write_bytes(b"another-completed-recording")
        with patch.object(ai, "probe", side_effect=self.fake_probe), \
                patch.object(ai, "run", side_effect=collision), \
                self.assertRaisesRegex(Blocked, "not overwritten"):
            ai.shorts(self.source, self.folder, self.segments, self.clips, self.cfg)
        self.assertEqual((self.folder / "short-01.mp4").read_bytes(), b"another-completed-recording")
        self.assertFalse((self.folder / "short-01.json").exists())

    def test_legacy_missing_and_malformed_manifests_block_without_rewriting(self):
        files = self.render()
        manifest = self.folder / "short-01.json"
        original, saved = manifest.read_bytes(), self.manifest()
        variants = [
            {"signature": dict(saved["signature"], version=2), "size": saved["size"]},
            {key: value for key, value in saved.items() if key != "sha256"},
            [],
        ]
        for value in variants:
            with self.subTest(value=type(value).__name__):
                manifest.write_text(json.dumps(value), encoding="utf-8")
                with self.assertRaises(Blocked):
                    ai.verify_short_outputs(self.folder, [files[0].name])
                with self.assertRaises(Blocked):
                    self.render()
        manifest.write_bytes(original)
        manifest.unlink()
        with self.assertRaisesRegex(Blocked, "manifest is missing"):
            ai.verify_short_outputs(self.folder, [files[0].name])
        self.assertEqual(len(self.render_calls), 1)

    def test_selected_names_and_manifest_paths_cannot_escape_job_folder(self):
        self.render()
        for names in (["../short-01.mp4"], ["short-01.mp4:secret"], ["short-01.mp4", "short-01.mp4"], [{}], "short-01.mp4"):
            with self.subTest(names=names), self.assertRaises(Blocked):
                ai.verify_short_outputs(self.folder, names)
        path = self.folder / "short-01.json"
        saved = self.manifest()
        saved["subtitle"]["file"] = "../outside.ass"
        path.write_text(json.dumps(saved), encoding="utf-8")
        with self.assertRaisesRegex(Blocked, "checksum"):
            ai.verify_short_outputs(self.folder, ["short-01.mp4"])

    def test_symbolic_link_outputs_are_rejected_when_supported(self):
        self.render()
        path = self.folder / "short-01.ass"
        outside = self.root / "outside.ass"
        outside.write_bytes(path.read_bytes())
        path.unlink()
        try:
            path.symlink_to(outside)
        except (OSError, NotImplementedError):
            self.skipTest("This Windows account cannot create symbolic links")
        with self.assertRaisesRegex(Blocked, "inside its job directory"):
            ai.verify_short_outputs(self.folder, ["short-01.mp4"])
        self.assertTrue(outside.is_file())

    def test_upload_verification_does_not_require_original_recording_to_remain(self):
        files = self.render()
        self.source.unlink()
        self.assertEqual(ai.verify_short_outputs(self.folder, [files[0].name]), files)

    def test_hardlink_source_and_short_output_are_rejected(self):
        alias = self.root / "source-hardlink.mkv"
        os.link(self.source, alias)
        try:
            with self.assertRaises(Blocked):
                ai.shorts(self.source, self.folder, self.segments, self.clips, self.cfg)
        finally:
            alias.unlink()
        files = self.render()
        out_alias = self.root / "short-hardlink.mp4"
        os.link(files[0], out_alias)
        try:
            with self.assertRaises(Blocked):
                ai.verify_short_outputs(self.folder, [files[0].name])
        finally:
            out_alias.unlink()


if __name__ == "__main__":
    unittest.main()
