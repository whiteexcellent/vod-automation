"""Offline public-Kick adapter tests; never download a real recording."""

import copy
import errno
import importlib.util
import json
import os
import tempfile
import time
import unittest
import uuid
from pathlib import Path
from unittest.mock import patch

from vod import kick_vod, runtime
from vod.db import DB
from vod.errors import Blocked, Paused, Retry, SourceNotReady, WaitingForSpace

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
    def __init__(self, raw=None, failure=None, action=None, on_metadata=None):
        self.raw = metadata() if raw is None else raw
        self.failure, self.action = failure, action
        self.on_metadata = on_metadata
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
                if owner.on_metadata:
                    owner.on_metadata()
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
            {"is_live": "false"}, {"_type": "playlist", "entries": []},
        ]
        for changes in variants:
            raw = metadata()
            raw.update(changes)
            with self.subTest(changes=changes), patch.object(kick_vod, "_client", Factory(raw)), self.assertRaises(Blocked):
                kick_vod.info(self.cfg, URL)
        with patch.object(kick_vod, "_client") as factory, self.assertRaises(Blocked):
            kick_vod.info(self.cfg, URL.replace("/jantoo/", "/other/"))
        factory.assert_not_called()

    def test_live_or_finalizing_archive_defers_without_downloading_media(self):
        for changes in ({"is_live": True}, {"live_status": "post_live"}, {"live_status": "is_upcoming"}):
            raw = metadata()
            raw.update(changes)
            fake = Factory(raw)
            with self.subTest(changes=changes), patch.object(kick_vod, "_client", fake), \
                    self.assertRaises(SourceNotReady) as caught:
                kick_vod.info(self.cfg, URL)
            self.assertEqual(caught.exception.retry_after, 300)
            self.assertEqual(fake.downloads, 0)
        raw = dict(metadata(), uploader_id="another", is_live=True)
        with patch.object(kick_vod, "_client", Factory(raw)), self.assertRaises(Blocked):
            kick_vod.info(self.cfg, URL)

    def test_wrapped_source_not_ready_keeps_retry_semantics(self):
        expected = SourceNotReady()
        outer = RuntimeError("metadata wrapper")
        outer.__cause__ = expected
        self.assertIs(kick_vod._error(outer), expected)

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

    def test_same_size_and_timestamp_cache_corruption_is_not_reused(self):
        with patch.object(kick_vod, "_client", Factory()), patch.object(kick_vod, "probe", return_value=self.actual):
            source, _ = kick_vod.download(self.cfg, self.job, self.folder)
        stat = source.stat()
        source.write_bytes(b"x" * stat.st_size)
        os.utime(source, ns=(stat.st_atime_ns, stat.st_mtime_ns))
        with patch.object(kick_vod, "_client") as client, patch.object(kick_vod, "probe") as probe:
            with self.assertRaisesRegex(Blocked, "içeriği doğrulanamadı"):
                kick_vod.download(self.cfg, self.job, self.folder)
        client.assert_not_called()
        probe.assert_not_called()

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

    def test_pause_during_metadata_prevents_first_media_request_and_can_resume(self):
        db = DB(self.folder / "runtime")
        folder = self.folder / "job"
        fake = Factory(on_metadata=lambda: runtime.save(self.cfg, db, {"paused": True}))
        def checkpoint(update):
            runtime.require_active(self.cfg, db)
        with patch.object(kick_vod, "_client", fake), patch.object(kick_vod, "probe") as probe:
            with self.assertRaises(Paused):
                kick_vod.download(self.cfg, self.job, folder, progress=checkpoint)
        self.assertEqual(len(fake.extractions), 1)
        self.assertEqual(fake.downloads, 0)
        probe.assert_not_called()
        self.assertEqual(list(folder.glob("*.mp4")), [])
        self.assertEqual(list(folder.glob("*.part")), [])
        runtime.save(self.cfg, db, {"paused": False})
        resumed = Factory()
        with patch.object(kick_vod, "_client", resumed), patch.object(kick_vod, "probe", return_value=self.actual):
            source, _ = kick_vod.download(self.cfg, self.job, folder, progress=checkpoint)
        self.assertEqual(resumed.downloads, 1)
        self.assertEqual(source.read_bytes(), b"media-fixture")

    def test_changed_config_pause_is_rechecked_after_metadata_without_callback(self):
        fake = Factory(on_metadata=lambda: self.cfg.update(automation_paused=True))
        with patch.object(kick_vod, "_client", fake), patch.object(kick_vod, "probe") as probe:
            with self.assertRaises(Paused):
                kick_vod.download(self.cfg, self.job, self.folder)
        self.assertEqual(fake.downloads, 0)
        probe.assert_not_called()

    def test_numeric_disk_full_errors_keep_partial_download_for_automatic_wait(self):
        errors = [OSError(errno.ENOSPC, "SECRET source write failed")]
        for code in (39, 112):
            error = OSError("SECRET Windows write failed")
            error.winerror = code
            errors.append(error)
        for error in errors:
            def fail(target, options):
                target.with_name(target.name + ".part").write_bytes(b"partial")
                raise error
            with self.subTest(error=error), tempfile.TemporaryDirectory() as folder, \
                    patch.object(kick_vod, "_client", Factory(action=fail)):
                with self.assertRaises(WaitingForSpace) as raised:
                    kick_vod.download(self.cfg, self.job, folder)
                self.assertGreater(raised.exception.required_bytes, raised.exception.free_bytes)
                self.assertNotIn("SECRET", str(raised.exception))
                self.assertEqual((Path(folder) / "kick-source.mp4.part").read_bytes(), b"partial")
                self.assertFalse(json.loads((Path(folder) / "kick-source-state.json").read_text())["complete"])

    @unittest.skipUnless(importlib.util.find_spec("yt_dlp"), "yt-dlp dependency not installed")
    def test_wrapped_download_disk_full_is_recognized_but_text_and_other_io_errors_are_not(self):
        from yt_dlp.utils import DownloadError, ExtractorError
        full = OSError(errno.ENOSPC, "SECRET disk write")
        nested = ExtractorError("download wrapper", cause=full)
        cases = [
            (DownloadError("SECRET download", exc_info=(type(full), full, None)), True),
            (DownloadError("SECRET nested", exc_info=(type(nested), nested, None)), True),
            (DownloadError("No space left on device"), False),
            (OSError(errno.EACCES, "No space left on device"), False),
        ]
        for error, expected_wait in cases:
            def fail(target, options):
                raise error
            with self.subTest(error=type(error).__name__, expected_wait=expected_wait), \
                    tempfile.TemporaryDirectory() as folder, patch.object(kick_vod, "_client", Factory(action=fail)):
                with self.assertRaises(Blocked) as raised:
                    kick_vod.download(self.cfg, self.job, folder)
                self.assertEqual(isinstance(raised.exception, WaitingForSpace), expected_wait)
                self.assertNotIn("SECRET", str(raised.exception))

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

    def test_archive_collects_more_than_ten_sorts_and_reports_provider_coverage(self):
        rows = []
        for number in range(1, 41):
            row = dict(metadata(), id=str(uuid.UUID(int=number)), timestamp=1700000000 + number,
                       _type="url_transparent", url="https://kick.com/jantoo/videos/" + str(uuid.UUID(int=number)))
            row.pop("formats")
            rows.append(row)
        fake = Factory({"_type": "playlist", "id": "jantoo", "entries": rows})
        with patch.object(kick_vod, "_client", fake):
            result = kick_vod.archive(self.cfg, limit=200)
        self.assertEqual(len(result["items"]), 40)
        self.assertEqual(result["items"][0]["id"], str(uuid.UUID(int=40)))
        self.assertEqual(result["scanned_count"], 40)
        self.assertFalse(result["truncated"])
        self.assertTrue(result["provider_exhausted"])
        self.assertFalse(result["history_complete"])
        self.assertEqual(result["coverage"], "provider_listing")
        self.assertEqual(fake.downloads, 0)

    def test_archive_limit_is_reported_without_assuming_provider_sort_order(self):
        first = dict(metadata(), _type="url", url=URL, timestamp=100)
        newest = dict(first, id=VID2, url=URL.replace(VID, VID2), timestamp=200)
        fake = Factory({"_type": "playlist", "id": "jantoo", "entries": [first, newest]})
        with patch.object(kick_vod, "_client", fake):
            result = kick_vod.archive(self.cfg, limit=1)
        self.assertEqual(result["items"][0]["id"], VID2)
        self.assertTrue(result["truncated"])
        self.assertTrue(result["provider_exhausted"])
        self.assertEqual(result["available_count"], 2)
        self.assertEqual(result["scanned_count"], 2)

    def test_archive_raw_budget_is_explicit_for_long_excluded_lists(self):
        private = dict(metadata(), _type="url", url=URL, availability="subscriber_only")
        rows = [private] * (kick_vod.MAX_ARCHIVE_ROWS + 1)
        with patch.object(kick_vod, "_client", Factory({"_type": "playlist", "id": "jantoo", "entries": rows})):
            result = kick_vod.archive(self.cfg, limit=200)
        self.assertEqual(result["items"], [])
        self.assertEqual(result["excluded_count"], kick_vod.MAX_ARCHIVE_ROWS)
        self.assertTrue(result["truncated"])
        self.assertFalse(result["provider_exhausted"])

    def test_archive_rejects_duplicate_records_and_failures_after_partial_iteration(self):
        row = dict(metadata(), _type="url", url=URL)
        with patch.object(kick_vod, "_client", Factory({"_type": "playlist", "id": "jantoo", "entries": [row, row]})):
            with self.assertRaises(Blocked):
                kick_vod.archive(self.cfg)
        class Partial:
            def __deepcopy__(self, memo): return self
            def __iter__(self):
                yield row
                raise TimeoutError("private media URL must not leak")
        with patch.object(kick_vod, "_client", Factory({"_type": "playlist", "id": "jantoo", "entries": Partial()})):
            with self.assertRaises(Retry):
                kick_vod.archive(self.cfg)
        for limit in (0, 501, True, "200"):
            with patch.object(kick_vod, "_client") as factory, self.assertRaises(ValueError):
                kick_vod.archive(self.cfg, limit=limit)
            factory.assert_not_called()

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
                self.assertEqual(kick_vod._options(self.cfg)["proxy"], "")

    def test_remote_url_rejects_multicast_reserved_and_mapped_ips(self):
        for bad in (
            "https://224.0.0.1/stream.m3u8",
            "https://[ff02::1]/stream.m3u8",
            "https://[::ffff:127.0.0.1]/stream.m3u8",
            "https://169.254.169.254/latest/meta-data",
        ):
            with self.subTest(url=bad), self.assertRaises(Blocked):
                kick_vod._remote_url(bad)
        for bad_ip in ("224.0.0.1", "ff02::1", "::ffff:127.0.0.1", "240.0.0.1"):
            with self.subTest(resolved_ip=bad_ip), patch.object(
                    kick_vod.socket, "getaddrinfo", return_value=[(2, 1, 6, "", (bad_ip, 443))]):
                with self.assertRaises(Blocked):
                    kick_vod._remote_url("https://media.example.org/file.m3u8", resolve=True)

    @unittest.skipUnless(importlib.util.find_spec("yt_dlp"), "yt-dlp not installed")
    def test_redirect_to_private_or_http_target_is_blocked_and_dns_is_pinned(self):
        import http.client
        import io
        from yt_dlp.networking.common import Request

        for target in (
            "http://127.0.0.1:8787/api/status",
            "https://169.254.169.254/latest/meta-data",
            "https://224.0.0.1/stream.m3u8",
            "file:///C:/Windows/win.ini",
        ):
            with self.subTest(redirect_target=target):
                calls = []
                def fake_getaddrinfo(host, port, *args, **kwargs):
                    calls.append(host)
                    return [(2, 1, 6, "", ("93.184.216.34", 443))]

                orig_https = http.client.HTTPSConnection
                class FakeHTTPSConnection(orig_https):
                    def __init__(self, host, port=None, key_file=None, cert_file=None,
                                 timeout=None, source_address=None, *, context=None, check_hostname=None):
                        http.client.HTTPConnection.__init__(self, host, port=port, timeout=timeout, source_address=source_address)
                        self._context = context
                    def connect(self):
                        self.sock = self._create_connection((self.host, self.port or 443), self.timeout, self.source_address)
                    def request(self, method, url, body=None, headers=None, encode_chunked=False):
                        self.connect()
                    def getresponse(self):
                        class Resp:
                            status = 302
                            code = 302
                            reason = "Found"
                            headers = http.client.HTTPMessage()
                            closed = False
                            def __init__(self):
                                self.headers["Location"] = target
                                self.msg = self.headers
                                self._fp = io.BytesIO(b"")
                            def info(self): return self.headers
                            def getheader(self, name, default=None): return self.headers.get(name, default)
                            def read(self, n=-1): return self._fp.read(n)
                            def readline(self, n=-1): return self._fp.readline(n)
                            def close(self): self.closed = True
                        return Resp()

                created_socks = []
                def fake_create_connection(address, **kwargs):
                    created_socks.append(address)
                    class DummySock:
                        def close(self): pass
                        def settimeout(self, t): pass
                    return DummySock()

                with patch.object(kick_vod.socket, "getaddrinfo", side_effect=fake_getaddrinfo), \
                        patch.object(kick_vod.socket, "create_connection", side_effect=fake_create_connection), \
                        patch.object(http.client, "HTTPSConnection", FakeHTTPSConnection):
                    with kick_vod._client(kick_vod._options(self.cfg), time.monotonic() + 10) as client:
                        with self.assertRaises(Blocked):
                            client.urlopen(Request("https://media.example.org/start.m3u8"))
                self.assertEqual(calls, ["media.example.org"])
                self.assertEqual(created_socks, [("93.184.216.34", 443)])

    def test_download_rejects_hardlink_source_and_preserves_remaining_space_estimate(self):
        outside = self.folder / "outside.mp4"
        outside.write_bytes(b"linked-bytes")
        job_dir = self.folder / "job-hardlink"
        job_dir.mkdir()
        os.link(outside, job_dir / "kick-source.mp4")
        with self.assertRaises(Blocked):
            kick_vod.download(self.cfg, self.job, job_dir)

        space_dir = self.folder / "job-space"
        free_state = {"bytes": 50_000_000}
        def fail_enospc(target, options):
            target.with_name(target.name + ".part").write_bytes(b"p" * 100)
            free_state["bytes"] = 1000
            raise OSError(errno.ENOSPC, "disk full")
        with patch.object(kick_vod, "_client", Factory(action=fail_enospc)), \
                patch("vod.media.shutil.disk_usage", side_effect=lambda p: type("U", (), {"free": free_state["bytes"]})()):
            with self.assertRaises(WaitingForSpace) as raised:
                kick_vod.download(self.cfg, self.job, space_dir)
        self.assertGreaterEqual(raised.exception.required_bytes, int(6_950_000 * 2.3) - 100)

        # Hardlinked .part file created mid-download must not reduce partial_after estimate
        linked_dir = self.folder / "job-space-hardlink"
        linked_outside = self.folder / "linked-part.bin"
        linked_outside.write_bytes(b"z" * 500_000)
        free_state["bytes"] = 50_000_000
        def fail_enospc_hardlink(target, options):
            os.link(linked_outside, target.with_name(target.name + ".part"))
            free_state["bytes"] = 1000
            raise OSError(errno.ENOSPC, "disk full")
        with patch.object(kick_vod, "_client", Factory(action=fail_enospc_hardlink)), \
                patch("vod.media.shutil.disk_usage", side_effect=lambda p: type("U", (), {"free": free_state["bytes"]})()):
            with self.assertRaises(WaitingForSpace) as raised_hl:
                kick_vod.download(self.cfg, self.job, linked_dir)
        self.assertGreaterEqual(raised_hl.exception.required_bytes, int(6_950_000 * 2.3))


if __name__ == "__main__":
    unittest.main()
