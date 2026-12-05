"""Offline public-Kick adapter tests; never download a real recording."""

import copy
import importlib.util
import json
import tempfile
import time
import unittest
from pathlib import Path
from unittest.mock import patch

from vod import kick_vod
from vod.errors import Blocked, Retry

VID = "01a1bc5a-50f0-7c46-bf5a-c23a3b1cacc1"
VID2 = "01a1b1dc-5f60-733f-bd64-aad6a9a73787"
URL = "https://kick.com/jantoo/videos/" + VID


def metadata():
    return {
        "id": VID, "title": "MEMUR ŞEFİ TANRIKULU | LSPD",
        "uploader_id": "jantoo", "channel": "jantoo",
        "availability": "public", "is_live": False, "duration": 10,
        "timestamp": 1796500000,
        "formats": [
            {"format_id": "720p60", "url": "https://media.example.org/720.m3u8?token=private",
             "height": 720, "width": 1280, "fps": 60, "tbr": 3400, "ext": "mp4",
             "vcodec": "avc1.64002A", "acodec": "mp4a.40.2", "protocol": "m3u8_native"},
            {"format_id": "1080p30", "url": "https://media.example.org/1080-30.m3u8",
             "height": 1080, "width": 1920, "fps": 30, "tbr": 6000, "ext": "mp4",
             "vcodec": "avc1.64002A", "acodec": "mp4a.40.2", "protocol": "m3u8_native"},
            {"format_id": "1080p60", "url": "https://media.example.org/1080-60.m3u8",
             "height": 1080, "width": 1920, "fps": 60, "tbr": 5560, "ext": "mp4",
             "vcodec": "avc1.64002A", "acodec": "mp4a.40.2", "protocol": "m3u8_native"},
        ],
    }


class Factory:
    def __init__(self, raw=None, failure=None, action=None):
        self.raw = metadata() if raw is None else raw
        self.failure, self.action = failure, action
        self.options = []
        self.downloads = 0
        self.extractions = []

    def __call__(self, options, deadline, listing=False):
        self.options.append(options)
        owner = self
        class Client:
            def __enter__(self): return self
            def __exit__(self, *args): pass
            def extract_info(self, url, download=False, process=False):
                owner.extractions.append((url, download, process, listing))
                if owner.failure:
                    raise owner.failure
                return copy.deepcopy(owner.raw)
            def process_ie_result(self, raw, download):
                owner.downloads += 1
                chosen = next(options["format"]({"formats": raw["formats"]}))
                target = Path(options["outtmpl"].replace("%(ext)s", chosen["ext"]))
                if owner.action:
                    return owner.action(target, options)
                target.write_bytes(b"media-fixture")
                for hook in options["progress_hooks"]:
                    hook({"status": "finished", "downloaded_bytes": target.stat().st_size})
                return raw
        return Client()


class KickVODTests(unittest.TestCase):
    def setUp(self):
        self.temp = tempfile.TemporaryDirectory(prefix="kick-vod-")
        self.folder = Path(self.temp.name)
        self.cfg = {"channel_slug": "jantoo", "minimum_free_gb": 0, "max_download_bytes": 100_000_000}
        self.actual = {"duration": 10, "width": 1920, "height": 1080, "nominal_fps": 60}
        self.job = {"source": URL}

    def tearDown(self):
        self.temp.cleanup()

    def test_canonical_url_is_narrow_and_normalized(self):
        self.assertEqual(kick_vod.canonical_url(URL.upper()), URL)
        self.assertEqual(kick_vod.canonical_url(URL.replace("kick.com", "www.kick.com") + "/"), URL)
        invalid = [None, 123, "http://kick.com/jantoo/videos/" + VID, "https://kick.com/video/" + VID,
                   "https://kick.com/jantoo", "https://kick.com/jantoo/videos",
                   URL + "?token=hidden", URL + "#t=0", URL + "/extra",
                   URL.replace("kick.com", "kick.com.evil.invalid"),
                   URL.replace("kick.com", "user:pass@kick.com"), URL.replace("kick.com", "kick.com:443"),
                   URL.replace("/jantoo/", "/%6aantoo/"), URL + "\nmalformed"]
        for value in invalid:
            with self.subTest(url=value), self.assertRaises(ValueError):
                kick_vod.canonical_url(value)

    def test_info_selects_highest_source_fps_without_exposing_media_urls(self):
        fake = Factory()
        with patch.object(kick_vod, "_client", fake):
            result = kick_vod.info(self.cfg, URL)
        self.assertEqual((result["height"], result["width"], result["fps"]), (1080, 1920, 60))
        self.assertEqual(result["format_id"], "1080p60")
        self.assertEqual(result["estimated_size"], 6_950_000)
        self.assertNotIn("media.example", json.dumps(result))
        self.assertNotIn("token", json.dumps(result))
        self.assertEqual(fake.downloads, 0)
        self.assertEqual(fake.extractions, [(URL, False, False, False)])
        options = fake.options[0]
        self.assertFalse(options["geo_bypass"])
        self.assertIsNone(options["cookiefile"])
        self.assertIsNone(options["cookiesfrombrowser"])
        self.assertIsNone(options["impersonate"])
        self.assertEqual(options["postprocessors"], [])
        self.assertEqual(options["fixup"], "never")

    def test_rejects_wrong_live_private_playlist_and_unverifiable_source(self):
        variants = [
            {"id": VID2}, {"uploader_id": "other"}, {"uploader_id": None},
            {"availability": "private"}, {"availability": "subscriber_only"}, {"availability": None},
            {"is_live": True}, {"live_status": "post_live"}, {"_type": "playlist", "entries": []},
        ]
        for changes in variants:
            raw = metadata()
            raw.update(changes)
            with self.subTest(changes=changes), patch.object(kick_vod, "_client", Factory(raw)), self.assertRaises(Blocked):
                kick_vod.info(self.cfg, URL)
        with patch.object(kick_vod, "_client") as factory, self.assertRaises(Blocked):
            kick_vod.info(self.cfg, URL.replace("/jantoo/", "/other/"))
        factory.assert_not_called()

    def test_drm_audio_only_and_unsafe_media_urls_are_rejected(self):
        for change in ({"has_drm": True}, {"vcodec": "none"}, {"acodec": "none"},
                       {"url": "file:///private"}, {"url": "https://127.0.0.1/private"},
                       {"url": "https://user:pass@media.example.org/file"}, {"ext": "../token"}):
            raw = metadata()
            raw["formats"] = [dict(raw["formats"][-1], **change)]
            with self.subTest(change=change), patch.object(kick_vod, "_client", Factory(raw)), self.assertRaises(Blocked):
                kick_vod.info(self.cfg, URL)

    def test_download_commits_identity_and_reuses_validated_cache(self):
        fake = Factory()
        with patch.object(kick_vod, "_client", fake), patch.object(kick_vod, "probe", return_value=self.actual):
            source, result = kick_vod.download(self.cfg, self.job, self.folder)
        self.assertEqual(source.name, "kick-source.mp4")
        self.assertEqual(fake.downloads, 1)
        saved = json.loads((self.folder / "kick-source-state.json").read_text(encoding="utf-8"))
        self.assertTrue(saved["complete"])
        self.assertEqual(saved["url"], URL)
        self.assertNotIn("media.example", json.dumps(saved))
        with patch.object(kick_vod, "_client", side_effect=AssertionError("cache must not connect")), \
                patch.object(kick_vod, "probe", return_value=self.actual):
            again, meta = kick_vod.download(self.cfg, self.job, self.folder)
        self.assertEqual((again, meta), (source, result))

    def test_cached_metadata_cannot_change_source_or_inject_raw_fields(self):
        with patch.object(kick_vod, "_client", Factory()), patch.object(kick_vod, "probe", return_value=self.actual):
            kick_vod.download(self.cfg, self.job, self.folder)
        marker = self.folder / "kick-source-state.json"
        saved = json.loads(marker.read_text(encoding="utf-8"))
        saved["metadata"]["url"] = URL.replace(VID, VID2)
        marker.write_text(json.dumps(saved), encoding="utf-8")
        with self.assertRaises(Blocked):
            kick_vod.download(self.cfg, self.job, self.folder)

    def test_changed_cached_bytes_are_not_reused(self):
        with patch.object(kick_vod, "_client", Factory()), patch.object(kick_vod, "probe", return_value=self.actual):
            source, _ = kick_vod.download(self.cfg, self.job, self.folder)
        source.write_bytes(b"modified")
        with self.assertRaises(Blocked):
            kick_vod.download(self.cfg, self.job, self.folder)

    def test_failed_download_keeps_partial_resume_state(self):
        def fail(target, options):
            target.with_name(target.name + ".part").write_bytes(b"partial")
            raise TimeoutError("timeout https://secret.invalid/?token=hidden")
        first = Factory(action=fail)
        with patch.object(kick_vod, "_client", first), self.assertRaises(Retry):
            kick_vod.download(self.cfg, self.job, self.folder)
        self.assertTrue((self.folder / "kick-source.mp4.part").exists())
        self.assertFalse(json.loads((self.folder / "kick-source-state.json").read_text())["complete"])
        def resume(target, options):
            part = target.with_name(target.name + ".part")
            self.assertEqual(part.read_bytes(), b"partial")
            self.assertTrue(options["continuedl"])
            target.write_bytes(b"complete-source")
            part.unlink()
        with patch.object(kick_vod, "_client", Factory(action=resume)), patch.object(kick_vod, "probe", return_value=self.actual):
            path, _ = kick_vod.download(self.cfg, self.job, self.folder)
        self.assertEqual(path.read_bytes(), b"complete-source")

    def test_preflight_reserves_download_and_prepared_copy(self):
        fake, checks = Factory(), []
        with patch.object(kick_vod, "_client", fake), patch.object(kick_vod, "probe", return_value=self.actual), \
                patch.object(kick_vod, "check_space", side_effect=lambda folder, needed, reserve: checks.append(needed)):
            kick_vod.download(self.cfg, self.job, self.folder)
        self.assertIn(int(6_950_000 * 2.3), checks)

    def test_file_size_and_progress_limits_block_before_overflow(self):
        self.cfg["max_download_bytes"] = 100
        fake = Factory()
        with patch.object(kick_vod, "_client", fake), self.assertRaises(Blocked):
            kick_vod.download(self.cfg, self.job, self.folder)
        self.assertEqual(fake.downloads, 0)
        raw = metadata()
        for item in raw["formats"]:
            item["tbr"] = None
        def oversized(target, options):
            options["progress_hooks"][0]({"status": "downloading", "downloaded_bytes": 101})
        with patch.object(kick_vod, "_client", Factory(raw, action=oversized)), self.assertRaises(Blocked):
            kick_vod.download(self.cfg, self.job, self.folder)

    def test_lower_frame_rate_or_wrong_resolution_is_not_accepted(self):
        for actual in (dict(self.actual, nominal_fps=30), dict(self.actual, width=1280), dict(self.actual, nominal_fps=None)):
            with tempfile.TemporaryDirectory() as folder, patch.object(kick_vod, "_client", Factory()), \
                    patch.object(kick_vod, "probe", return_value=actual), self.assertRaises(Blocked):
                kick_vod.download(self.cfg, self.job, folder)

    def test_errors_are_sanitized_and_403_is_never_retried_as_a_challenge(self):
        cases = [(RuntimeError("HTTP Error 403: https://cdn.invalid/?secret=x"), Blocked),
                 (TimeoutError("https://private.invalid/?token=x"), Retry),
                 (RuntimeError("HTTP Error 429: cookie=secret"), Retry)]
        for error, expected in cases:
            with self.subTest(error=error), patch.object(kick_vod, "_client", Factory(failure=error)):
                with self.assertRaises(expected) as raised:
                    kick_vod.info(self.cfg, URL)
                self.assertNotIn("https://", str(raised.exception))
                self.assertNotIn("secret", str(raised.exception))
                self.assertNotIn("token", str(raised.exception))

    def test_recent_is_flat_bounded_and_only_public_completed_archives(self):
        public = dict(metadata(), _type="url_transparent", url=URL + "#__youtubedl_smuggle=hidden")
        public.pop("formats")
        older = dict(public, id=VID2, url=URL.replace(VID, VID2), timestamp=1700000000)
        raw = {"_type": "playlist", "id": "jantoo", "entries": [
            dict(public, is_live=True), dict(public, availability="subscriber_only"), public, older]}
        fake = Factory(raw)
        with patch.object(kick_vod, "_client", fake):
            result = kick_vod.recent(self.cfg, limit=2)
        self.assertEqual([r["id"] for r in result], [VID, VID2])
        self.assertEqual(result[0]["url"], URL)
        self.assertEqual(fake.extractions, [("https://kick.com/jantoo/videos", False, False, True)])
        self.assertEqual(fake.downloads, 0)
        self.assertNotIn("formats", result[0])

    def test_recent_never_treats_invalid_or_failed_listing_as_empty_success(self):
        for raw in (None, {}, {"_type": "playlist", "id": "other", "entries": []},
                    {"_type": "playlist", "id": "jantoo", "entries": [None]}):
            with patch.object(kick_vod, "_client", Factory(raw=raw)), self.assertRaises(Blocked):
                kick_vod.recent(self.cfg)
        with patch.object(kick_vod, "_client", Factory(failure=TimeoutError("network"))), self.assertRaises(Retry):
            kick_vod.recent(self.cfg)
        with self.assertRaises(ValueError):
            kick_vod.recent(self.cfg, limit=100)

    @unittest.skipUnless(importlib.util.find_spec("yt_dlp"), "yt-dlp not installed")
    def test_real_client_uses_only_plain_handler_and_an_empty_cookie_jar(self):
        from yt_dlp.networking.common import _REQUEST_HANDLERS
        class ForbiddenHandler:
            def __init__(self, **kwargs):
                raise AssertionError("optional browser handler must not be instantiated")
        with patch.dict(_REQUEST_HANDLERS, {"CurlCffi": ForbiddenHandler}):
            with kick_vod._client(kick_vod._options(self.cfg), time.monotonic() + 10) as client:
                self.assertEqual(set(client._request_director.handlers), {"Urllib"})
                self.assertEqual(client._get_available_impersonate_targets(), [])
                self.assertEqual(len(client.cookiejar), 0)
                self.assertIsInstance(client.cookiejar._policy, kick_vod._NoCookies)
                self.assertEqual(set(client._ies), {"KickVOD"})


if __name__ == "__main__":
    unittest.main()
