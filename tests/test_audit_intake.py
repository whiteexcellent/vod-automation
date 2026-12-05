"""Independent offline audit proofs; no service, network, model or package calls.

These contract tests reproduce the v0.5 intake defects and guard their fixes.
Every database and download artifact is created under a TemporaryDirectory.
"""

import tempfile
import unittest
from pathlib import Path
from unittest.mock import patch

from vod import kick_vod, worker
from vod.config import DEFAULTS
from vod.db import DB
from vod.errors import Paused, Retry, SourceNotReady, WaitingForSpace


VIDEO_ID = "00000000-0000-0000-0000-000000000001"
VIDEO_URL = "https://kick.com/jantoo/videos/" + VIDEO_ID


class DownloadWrapper(Exception):
    """The retained exc_info shape supported by the production adapter itself."""

    def __init__(self, cause):
        super().__init__("download wrapper")
        self.exc_info = (type(cause), cause, None)


class WrappedHookClient:
    def __init__(self, options, deadline, *, listing=False):
        self.options = options

    def __enter__(self):
        return self

    def __exit__(self, *args):
        return None

    def extract_info(self, *args, **kwargs):
        return {
            "id": VIDEO_ID, "title": "Offline audit", "uploader_id": "jantoo",
            "availability": "public", "is_live": False, "duration": 10,
            "formats": [{"format_id": "source", "url": "https://media.example.invalid/source.mp4",
                         "ext": "mp4", "protocol": "https", "height": 720, "width": 1280,
                         "fps": 30, "vcodec": "h264", "acodec": "aac", "filesize": 100}],
        }

    def process_ie_result(self, raw, download):
        target = Path(self.options["outtmpl"].replace("%(ext)s", "mp4") + ".part")
        target.write_bytes(b"partial fixture")
        try:
            self.options["progress_hooks"][0]({"status": "downloading", "downloaded_bytes": 15})
        except Exception as cause:
            raise DownloadWrapper(cause) from None
        raise AssertionError("The injected hook failure was not reached")


class IntakeAuditTests(unittest.TestCase):
    def setUp(self):
        self.temporary = tempfile.TemporaryDirectory(prefix="vod-audit-intake-")
        self.addCleanup(self.temporary.cleanup)
        self.root = Path(self.temporary.name)
        self.cfg = dict(DEFAULTS, data_dir=str(self.root), channel_slug="jantoo",
                        minimum_free_gb=0, max_download_bytes=1000000)
        self.db = DB(self.root)
        self.job_id = self.db.enqueue(VIDEO_URL, "kick_vod", "Offline audit",
                                      fingerprint="kick-vod:" + VIDEO_ID)

    def test_wrapped_progress_disk_wait_retains_waiting_space_and_attempt_budget(self):
        # Both preflight checks pass, then the real progress hook detects that
        # capacity was consumed while downloading. The downloader retains that
        # exact typed cause inside its wrapper.
        wait = WaitingForSpace(2048, 1024, retry_after=300)
        with patch.object(kick_vod, "_client", WrappedHookClient), \
                patch.object(kick_vod, "check_space", side_effect=[None, None, wait]):
            self.assertTrue(worker.once(self.cfg, self.db))
        saved = self.db.get(self.job_id)
        self.assertTrue((self.root / "jobs" / self.job_id / "kick-source.mp4.part").exists())
        self.assertEqual((saved["state"], saved["attempts"]), ("waiting_space", 0))

    def test_wrapped_progress_deadline_retains_retry_semantics(self):
        deadline = Retry("Kick VOD işlemi zaman sınırına ulaştı; kısmi indirme korunuyor", retry_after=60)
        with patch.object(kick_vod, "_client", WrappedHookClient), \
                patch.object(kick_vod, "check_space"), \
                patch.object(kick_vod, "_check_deadline", side_effect=deadline):
            self.assertTrue(worker.once(self.cfg, self.db))
        saved = self.db.get(self.job_id)
        self.assertTrue((self.root / "jobs" / self.job_id / "kick-source.mp4.part").exists())
        self.assertEqual(saved["state"], "retry")

    def test_unwrapped_control_priority_keeps_pause_and_storage_wait_semantics(self):
        retry = Retry("temporary", retry_after=60)
        wait = WaitingForSpace(2048, 1024)
        retry.__cause__ = wait
        self.assertIs(kick_vod._error(DownloadWrapper(retry)), wait)
        source = SourceNotReady()
        wait.__cause__ = source
        paused = Paused("paused")
        source.__context__ = paused
        self.assertIs(kick_vod._error(DownloadWrapper(retry)), paused)


if __name__ == "__main__":
    unittest.main()
