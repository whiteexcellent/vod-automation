"""Offline media/AI regressions, including the former Windows ASS-path bug."""

import json
import math
import os
import shutil
import tempfile
import unittest
from pathlib import Path
from types import SimpleNamespace
from unittest.mock import patch

from vod import ai, media
from vod.errors import Blocked, Retry


class HighlightTests(unittest.TestCase):
    def test_word_boundaries_and_plain_chat_do_not_create_false_moments(self):
        ordinary = [{"start": 1, "end": 7, "text": "Bu plan için alan seçelim, abi sonra orada buluşalım."}]
        self.assertEqual(ai.candidates(ordinary, 100), [])

    def test_ranked_candidates_are_bounded_and_nonoverlapping(self):
        segments = [
            {"start": 20, "end": 24, "text": "Polis peşimizde, kaç!"},
            {"start": 22, "end": 25, "text": "Polis durduruyor, silahı var!"},
            {"start": 110, "end": 115, "text": "Şaka mı, inanamıyorum!"},
        ]
        clips = ai.candidates(segments, 150, count=3, length=30)
        self.assertEqual(len(clips), 2)
        self.assertLessEqual(clips[0]["end"], clips[1]["start"])
        for clip in clips:
            self.assertGreaterEqual(clip["start"], 0)
            self.assertLessEqual(clip["end"], 150)
            self.assertTrue(clip["review_required"])
            self.assertEqual(clip["selection_method"], "transcript_heuristic_v2")
            self.assertTrue(clip["reasons"])
        self.assertEqual(ai.candidates(segments, 150, count=0), [])

    def test_fivem_rp_cues_match_expected_categories_without_plain_chat_false_positives(self):
        cases = [
            ("Siren sesi geliyor, gözaltı yapıyorlar!", "polis"),
            ("Gazla bas gaza, yakalanma!", "kovalamaca"),
            ("Çatışma çıktı, bomba kurmuşlar, kurtar!", "tehlike"),
            ("Ciddi misin, eyvah mahvolduk!", "tepki"),
            ("Kafayı yedi, rezil olduk!", "mizah_adayi"),
        ]
        for text, expected_reason in cases:
            with self.subTest(expected=expected_reason):
                clips = ai.candidates([{"start": 20, "end": 25, "text": text}], 90, count=1, length=30)
                self.assertEqual(len(clips), 1)
                self.assertIn(expected_reason, clips[0]["reasons"])
        calm = [
            {"start": 5, "end": 12, "text": "Bugün hava çok güzel, haritada öylesine geziyoruz."},
            {"start": 20, "end": 26, "text": "Bu plan için alan seçelim, abi sonra orada buluşalım."},
        ]
        self.assertEqual(ai.candidates(calm, 90, count=3, length=30), [])

    def test_invalid_bounds_are_rejected(self):
        for value in (float("nan"), float("inf"), -1):
            with self.assertRaises(ValueError):
                ai.candidates([], value)
        with self.assertRaises(ValueError):
            ai.candidates([], 100, count=-1)

    def test_timestamp_rounding_carries_minutes(self):
        self.assertEqual(ai.ass_time(59.999), "0:01:00.00")
        self.assertEqual(ai.ass_time(3599.999), "1:00:00.00")
        self.assertEqual(ai._srt_time(59.9999), "00:01:00,000")

    def test_subtitle_commands_cannot_be_injected(self):
        text = ai._ass_text("{\\pos(1,1)} Güzel\r\nDialogue: 0,0")
        self.assertNotIn("{", text)
        self.assertNotIn("\\", text)
        self.assertNotIn("\n", text)
        self.assertIn("Güzel", text)
        self.assertEqual(media.clean_text("merhaba\n dünya"), "merhaba dünya")

    def test_chapters_require_three_entries(self):
        self.assertEqual(ai.chapters([{"start": 70, "text": "Merhaba"}], 150), "")
        result = ai.chapters([{"start": t, "text": f"Bölüm {t}"} for t in (70, 140, 210)], 300)
        self.assertTrue(result.startswith("00:00 "))
        self.assertEqual(len(result.splitlines()), 4)

    def test_overlapping_transcription_words_belong_to_one_chunk(self):
        words = [SimpleNamespace(start=0, end=1, word="önce"),
                 SimpleNamespace(start=2, end=3, word="şimdi")]
        segment = SimpleNamespace(start=0, end=3, text="önce şimdi", words=words, no_speech_prob=0)
        rows = ai._normalize_chunk([segment], offset=28, lo=30, hi=60)
        self.assertEqual(rows[0]["text"], "şimdi")
        self.assertEqual(rows[0]["start"], 30)

    def test_url_rejects_credentials_redirect_style_and_private_dns(self):
        public = [(2, 1, 6, "", ("93.184.216.34", 443))]
        with patch.object(media.socket, "getaddrinfo", return_value=public):
            self.assertEqual(media.validate_vod_url("https://vod.example.com/file.mp4?sig=x", ["vod.example.com"]),
                             "https://vod.example.com/file.mp4?sig=x")
            for url in ("http://vod.example.com/a", "https://vod.example.com:80/a", "https://user:pass@vod.example.com/a",
                        "https://other.example.com/a", "https://vod.example.com/a#x"):
                with self.assertRaises(Blocked):
                    media.validate_vod_url(url, ["vod.example.com"])
        with patch.object(media.socket, "getaddrinfo", return_value=[(2, 1, 6, "", ("127.0.0.1", 443))]):
            with self.assertRaises(Blocked):
                media.validate_vod_url("https://vod.example.com/a", ["vod.example.com"])
        for bad_ip in ("224.0.0.1", "ff02::1", "::ffff:127.0.0.1"):
            with self.subTest(ip=bad_ip), patch.object(media.socket, "getaddrinfo", return_value=[(2, 1, 6, "", (bad_ip, 443))]):
                with self.assertRaises(Blocked):
                    media.validate_vod_url("https://vod.example.com/a", ["vod.example.com"])

    def test_direct_source_zero_bytes_without_content_length_retries(self):
        class EmptyResponse:
            status_code = 200
            headers = {"Content-Type": "video/mp4"}
            def __enter__(self): return self
            def __exit__(self, *args): pass
            def iter_content(self, size): return iter(())

        with tempfile.TemporaryDirectory() as tmp:
            with patch.object(media, "validate_vod_url", return_value="https://vod.example.com/a.mp4"), \
                    patch("requests.get", return_value=EmptyResponse()):
                with self.assertRaises(Retry):
                    media.source_file({"kind": "vod", "source": "https://vod.example.com/a.mp4"},
                                      {"minimum_free_gb": 0, "vod_allowed_hosts": ["vod.example.com"]},
                                      tmp)


@unittest.skipUnless(shutil.which("ffmpeg") and shutil.which("ffprobe"), "FFmpeg not installed")
class MediaIntegrationTests(unittest.TestCase):
    @classmethod
    def setUpClass(cls):
        prefix = "vod QA ç ' " if os.name == "nt" else "vod QA ç ' C: "
        cls.temp = tempfile.TemporaryDirectory(prefix=prefix)
        cls.root = Path(cls.temp.name)
        cls.source = cls.root / "Yayın ' örnek.mkv"
        media.run("ffmpeg", "-nostdin", "-hide_banner", "-loglevel", "error", "-y",
                  "-f", "lavfi", "-i", "testsrc2=size=320x180:rate=12", "-f", "lavfi", "-i",
                  "sine=frequency=440:sample_rate=16000", "-t", "16", "-c:v", "libx264", "-threads", "1",
                  "-g", "12", "-preset", "ultrafast", "-c:a", "aac", cls.source)

    @classmethod
    def tearDownClass(cls):
        cls.temp.cleanup()

    def folder(self, label):
        result = self.root / label
        result.mkdir(exist_ok=True)
        return result

    def test_remux_reuses_committed_manifest_and_rejects_changed_settings(self):
        folder = self.folder("hazır kayıt")
        cfg = {"minimum_free_gb": 0}
        paths, info = media.prepare(self.source, folder, cfg)
        self.assertEqual(len(paths), 1)
        self.assertAlmostEqual(media.probe(paths[0])["duration"], info["duration"], delta=0.2)
        before = paths[0].stat().st_mtime_ns
        again, _ = media.prepare(self.source, folder, cfg)
        self.assertEqual(again, paths)
        self.assertEqual(paths[0].stat().st_mtime_ns, before)
        with self.assertRaises(Blocked):
            media.prepare(self.source, folder, {"minimum_free_gb": 0, "part_seconds": 5})

    def test_keyframe_split_covers_recording(self):
        paths, info = media.prepare(self.source, self.folder("bölümler"), {"minimum_free_gb": 0, "part_seconds": 5})
        self.assertGreater(len(paths), 1)
        durations = [media.probe(p)["duration"] for p in paths]
        self.assertAlmostEqual(sum(durations), info["duration"], delta=1)
        self.assertLess(max(durations), 6)

    def test_short_renders_under_unicode_apostrophe_and_colon_parent(self):
        folder = self.folder("Shorts ' Türkçe test")
        clips = [{"start": 1, "end": 4, "label": "Polis geliyor"}]
        segments = [{"start": 1.2, "end": 3.3, "text": "Polis geliyor, yardım et!", "words": []}]
        cfg = {"minimum_free_gb": 0, "shorts_width": 360, "shorts_height": 640, "ffmpeg_threads": 1}
        files = ai.shorts(self.source, folder, segments, clips, cfg)
        result = media.probe(files[0])
        self.assertEqual((result["width"], result["height"]), (360, 640))
        self.assertAlmostEqual(result["duration"], 3, delta=0.2)
        self.assertTrue(result["audio"])
        self.assertIn("Polis", (folder / "short-01.ass").read_text(encoding="utf-8-sig"))
        # Durable cache avoids recomputing or replacing bytes on an upload retry.
        before = files[0].stat().st_mtime_ns
        self.assertEqual(ai.shorts(self.source, folder, segments, clips, cfg), files)
        self.assertEqual(before, files[0].stat().st_mtime_ns)

    def test_thumbnail_is_turkish_capable_and_upload_sized(self):
        from PIL import Image
        output = self.folder("kapak") / "thumbnail.jpg"
        media.thumbnail(self.source, output, "Şaşırtıcı kovalamaca: Çığlıklar ve özgürlük mücadelesi")
        with Image.open(output) as image:
            self.assertEqual(image.size, (1280, 720))
        self.assertLess(output.stat().st_size, 2_000_000)

    def test_dark_source_still_gets_a_valid_thumbnail(self):
        folder = self.folder("karanlık")
        source, output = folder / "black.mp4", folder / "thumbnail.jpg"
        media.run("ffmpeg", "-nostdin", "-loglevel", "error", "-y", "-f", "lavfi", "-i",
                  "color=c=black:s=320x180:r=12", "-t", "1", "-c:v", "libx264", "-threads", "1", source)
        media.thumbnail(source, output, "Karanlık sahne")
        self.assertGreater(output.stat().st_size, 1000)

    def test_playlist_is_not_opened_as_a_network_media_input(self):
        path = self.folder("playlist") / "bad.mp4"
        path.write_text("#EXTM3U\n#EXTINF:4,\nhttps://example.com/not-fetched.ts\n")
        with self.assertRaises(Blocked):
            media.probe(path)

    def test_transcription_is_chunked_checkpointed_and_does_not_download_a_model(self):
        folder = self.folder("transkript")
        cfg = {"minimum_free_gb": 0, "ai_chunk_seconds": 30, "whisper_model": "offline-test"}
        fake_info = {"duration": 65, "audio": True, "audio_streams": 1}
        calls = []
        class Model:
            def transcribe(self, path, **kwargs):
                calls.append(path)
                return iter([SimpleNamespace(start=5, end=6, text="Polis geliyor", words=[], no_speech_prob=0)]), None
        def fake_run(*args, **kwargs):
            Path(args[-1]).write_bytes(b"placeholder")
            return ""
        with patch.object(ai, "probe", return_value=fake_info), patch.object(ai, "run", side_effect=fake_run), \
                patch.object(ai, "_model", return_value=Model()) as loader:
            result = ai.transcribe(self.source, folder, cfg)
            self.assertEqual(len(result), 3)
            self.assertEqual([r["start"] for r in result], [5, 33, 63])
            self.assertEqual(loader.call_count, 1)
            self.assertEqual(len(calls), 3)
            self.assertFalse(list(folder.rglob("*.wav")))
            self.assertEqual(ai.transcribe(self.source, folder, cfg), result)
            self.assertEqual(loader.call_count, 1)
        self.assertTrue((folder / "transcript.srt").exists())


if __name__ == "__main__":
    unittest.main()
