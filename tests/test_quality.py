"""Actual media comparisons for quality preservation, without platform accounts."""

import shutil
import tempfile
import unittest
from pathlib import Path

from vod import media
from vod.errors import Blocked


@unittest.skipUnless(shutil.which("ffmpeg") and shutil.which("ffprobe"), "FFmpeg not installed")
class QualityTests(unittest.TestCase):
    @classmethod
    def setUpClass(cls):
        cls.temp = tempfile.TemporaryDirectory(prefix="vod-quality-")
        cls.root = Path(cls.temp.name)
        cls.source = cls.root / "motion-59.94.mkv"
        media.run("ffmpeg", "-nostdin", "-loglevel", "error", "-y", "-f", "lavfi", "-i",
                  "testsrc2=size=320x180:rate=60000/1001", "-t", "2", "-c:v", "libx264",
                  "-threads", "1", "-preset", "ultrafast", "-pix_fmt", "yuv420p", cls.source)

    @classmethod
    def tearDownClass(cls):
        cls.temp.cleanup()

    @staticmethod
    def decoded_frame_hashes(path):
        output = media.run("ffmpeg", "-nostdin", "-loglevel", "error", *media.INPUT_OPTIONS,
                           "-i", path, "-map", "0:v:0", "-an", "-fps_mode", "passthrough",
                           "-f", "framemd5", "-")
        return [line.split(",")[-1].strip() for line in output.splitlines()
                if line.strip() and not line.startswith("#")]

    def test_remux_keeps_every_decoded_frame_and_fractional_fps(self):
        paths, details = media.prepare(self.source, self.root / "copy", {"minimum_free_gb": 0})
        quality = details["quality"]
        self.assertEqual(quality["mode"], "copy")
        self.assertTrue(quality["video_stream_unchanged"])
        self.assertAlmostEqual(quality["output"]["fps"], 60000 / 1001, delta=0.1)
        original = self.decoded_frame_hashes(self.source)
        prepared = self.decoded_frame_hashes(paths[0])
        self.assertGreater(len(original), 100)
        self.assertEqual(original, prepared)
        self.assertTrue((paths[0].parent / "quality.json").is_file())

    def test_unexpected_downscale_or_frame_drop_fails_quality_gate(self):
        source = media.probe(self.source)
        for change in ({"height": 90, "width": 160}, {"nominal_fps": 30}):
            with self.subTest(change=change), self.assertRaises(Blocked):
                media.quality_report(source, [dict(source, **change)])

    def test_reencoding_requires_explicit_policy_and_is_disclosed(self):
        source = self.root / "lossless-source.mkv"
        media.run("ffmpeg", "-nostdin", "-loglevel", "error", "-y", "-f", "lavfi", "-i",
                  "testsrc2=size=160x90:rate=12", "-t", "1", "-c:v", "ffv1", "-threads", "1", source)
        with self.assertRaises(Blocked):
            media.prepare(source, self.root / "preserve", {"minimum_free_gb": 0})
        _, details = media.prepare(source, self.root / "compatible",
                                   {"minimum_free_gb": 0, "video_reencode_policy": "compatible"})
        self.assertEqual(details["quality"]["mode"], "encode")
        self.assertFalse(details["quality"]["video_stream_unchanged"])
        self.assertEqual((details["quality"]["output"]["width"], details["quality"]["output"]["height"]), (160, 90))


if __name__ == "__main__":
    unittest.main()
