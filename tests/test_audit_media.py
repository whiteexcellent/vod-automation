"""Offline witnesses for generated-cover output isolation."""

import tempfile
import unittest
from pathlib import Path
from unittest.mock import patch

from PIL import Image

from vod import media
from vod.errors import Blocked


class GeneratedCoverIsolationTests(unittest.TestCase):
    def setUp(self):
        self.temp = tempfile.TemporaryDirectory(prefix="vod-cover-audit-")
        self.addCleanup(self.temp.cleanup)
        self.root = Path(self.temp.name)
        self.folder = self.root / "job"
        self.folder.mkdir()
        self.source = self.root / "source.mkv"
        self.source.write_bytes(b"fixture-media")
        self.victim = self.root / "outside.jpg"
        self.victim.write_bytes(b"preserve-existing-file")

    def link(self, path, target):
        try:
            path.symlink_to(target)
        except (OSError, NotImplementedError):
            self.skipTest("This account cannot create symbolic links")

    @staticmethod
    def frame(*args, **kwargs):
        Image.new("RGB", (1280, 720), "#315588").save(Path(args[-1]), format="JPEG")
        return ""

    def execute(self, path):
        with patch.object(media, "probe", return_value={"duration": 2}), \
                patch.object(media, "run", side_effect=self.frame):
            media.thumbnail(self.source, path, "Yayın başlığı")

    def test_generated_cover_rejects_link_without_overwriting_target(self):
        out = self.folder / "thumbnail.jpg"
        self.link(out, self.victim)
        original = self.victim.read_bytes()
        with self.assertRaises(Blocked):
            self.execute(out)
        self.assertEqual(self.victim.read_bytes(), original)
        self.assertTrue(out.is_symlink())

    def test_predictable_old_temporary_link_is_never_followed(self):
        out = self.folder / "thumbnail.jpg"
        old_tmp = self.folder / "thumbnail.tmp.jpg"
        self.link(old_tmp, self.victim)
        original = self.victim.read_bytes()
        self.execute(out)
        self.assertEqual(self.victim.read_bytes(), original)
        self.assertTrue(old_tmp.is_symlink())
        self.assertFalse(out.is_symlink())
        with Image.open(out) as image:
            self.assertEqual(image.format, "JPEG")

    def test_failed_thumbnail_encoding_preserves_existing_cover_and_cleans_draft(self):
        out = self.folder / "thumbnail.jpg"
        out.write_bytes(b"preserve-current-cover")
        original_save = Image.Image.save

        def save(image, fp, *args, **kwargs):
            if hasattr(fp, "write"):
                fp.write(b"partial-encoding")
                raise OSError("Synthetic encoder failure")
            return original_save(image, fp, *args, **kwargs)

        with patch.object(Image.Image, "save", new=save), self.assertRaises(OSError):
            self.execute(out)
        self.assertEqual(out.read_bytes(), b"preserve-current-cover")
        self.assertEqual(list(self.folder.glob("thumbnail.*.tmp.jpg")), [])


if __name__ == "__main__":
    unittest.main()
