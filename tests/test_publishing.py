"""Offline publication settings, exact custom images and snapshot integrity."""

import hashlib
import io
import json
import os
import tempfile
import unittest
from concurrent.futures import ThreadPoolExecutor
from datetime import datetime, timezone
from pathlib import Path
from unittest.mock import patch

from PIL import Image

from vod import publishing, runtime
from vod.config import DEFAULTS
from vod.db import DB
from vod.errors import Blocked


def picture(kind="PNG", color=(25, 80, 120), size=(64, 36)):
    output = io.BytesIO()
    Image.new("RGB", size, color).save(output, format=kind)
    return output.getvalue()


class PublishingTests(unittest.TestCase):
    def setUp(self):
        self.temp = tempfile.TemporaryDirectory(prefix="vod-publishing-")
        self.addCleanup(self.temp.cleanup)
        self.root = Path(self.temp.name).resolve()
        self.cfg = dict(DEFAULTS, data_dir=str(self.root / "data"), channel_slug="jantoo", minimum_free_gb=0)
        self.db = DB(self.cfg["data_dir"])
        self.job = {"created": datetime(2026, 12, 5, 10, tzinfo=timezone.utc).timestamp(), "review": None}

    def save(self, **changes):
        return publishing.save(self.cfg, self.db, changes)

    def cover(self, **kwargs):
        return publishing.store_cover(self.cfg, picture(**kwargs))

    def resolve(self, job=None, source="İlk yayın", timestamp=None):
        return publishing.resolve(self.cfg, self.db, job or self.job, source, timestamp)

    def test_defaults_and_local_preferences_work_while_automation_is_paused(self):
        runtime.save(self.cfg, self.db, {"paused": True})
        current = publishing.status(self.cfg, self.db)
        self.assertEqual((current["revision"], current["privacy"], current["title_template"], current["thumbnail"]),
                         (0, "private", "{source_title}", None))
        self.assertEqual(current["title_example"], "FiveM RP")
        asset = self.cover()
        saved = self.save(title_template="{channel} | {source_title}", thumbnail_mode="custom",
                          thumbnail_asset=asset["asset_id"], expected_revision=0)
        self.assertEqual(saved["revision"], 1)
        reopened = DB(self.cfg["data_dir"])
        self.assertEqual(publishing.status(self.cfg, reopened)["thumbnail"], asset)
        self.assertTrue(runtime.is_paused(self.cfg, self.db))
        self.assertEqual(self.db.list(), [])

    def test_title_template_uses_turkish_date_and_stable_job_fallback(self):
        self.save(title_template="{channel} | {date} | {source_title}")
        source_stamp = datetime(2026, 12, 5, 21, 30, tzinfo=timezone.utc).timestamp()
        self.assertEqual(self.resolve(timestamp=source_stamp)["title"], "jantoo | 2026-12-06 | İlk yayın")
        with patch("vod.publishing.time.time", return_value=1):
            first = self.resolve()
        with patch("vod.publishing.time.time", return_value=999999):
            second = self.resolve()
        self.assertEqual(first, second)
        self.assertIn("2026-12-05", first["title"])
        with self.assertRaises(Blocked):
            publishing.resolve(self.cfg, self.db, {}, "Yayın")

    def test_literal_braces_unicode_and_long_titles_are_deterministic(self):
        self.save(title_template="{{Arşiv}}  {source_title}")
        self.assertEqual(self.resolve(source="A  B\nC<>\x00")["title"], "{Arşiv} A B C")
        self.save(title_template="{source_title}")
        result = self.resolve(source="ş" * 150)["title"]
        self.assertEqual(result, "ş" * 100)
        self.assertEqual(self.resolve(source="ş" * 150)["title"], result)

    def test_templates_reject_executable_formatting_and_invalid_input(self):
        invalid = ["{source_title.__class__}", "{source_title[0]}", "{date:%Y}", "{date:}", "{source_title!r}",
                   "{unknown}", "{}", "{0}", "{", "}", "", "   ", "a\nb", "<title>",
                   "x" * 251, "\ud800", None, 12]
        for value in invalid:
            with self.subTest(value=value), self.assertRaises(ValueError):
                self.save(title_template=value)
        self.assertEqual(publishing.status(self.cfg, self.db)["revision"], 0)

    def test_profile_revisions_reject_stale_changes_and_readonly_privacy(self):
        self.save(title_template="Birinci", expected_revision=0)
        for payload in ({"title_template": "İkinci", "expected_revision": 0},
                        {"privacy": "public"}, {"privacy": "private", "title_template": "Başlık"},
                        {"expected_revision": 1}, {"title_template": "Başlık", "expected_revision": True},
                        {"server_url": "https://untrusted.invalid"}, {}):
            with self.subTest(payload=payload), self.assertRaises(ValueError):
                publishing.save(self.cfg, self.db, payload)
        current = publishing.status(self.cfg, self.db)
        self.assertEqual((current["title_template"], current["privacy"], current["revision"]), ("Birinci", "private", 1))

    def test_saved_corrupt_profile_is_not_silently_replaced_by_defaults(self):
        for value in (None, {}, {"privacy": "public"}, "invalid", []):
            with self.subTest(value=value):
                with self.db.conn() as connection:
                    connection.execute("INSERT OR REPLACE INTO settings(key,value) VALUES(?,?)",
                                       (publishing.SETTINGS, json.dumps(value)))
                with self.assertRaises(Blocked):
                    self.resolve()
                with self.assertRaises(Blocked):
                    publishing.status(self.cfg, self.db)
        with self.db.conn() as connection:
            connection.execute("UPDATE settings SET value='not-json' WHERE key=?", (publishing.SETTINGS,))
        with self.assertRaises(Blocked):
            self.resolve()

    def test_profile_custom_cover_requires_an_existing_verified_asset(self):
        missing = "f" * 64 + ".jpg"
        for asset in (None, "../image.jpg", "/image.jpg", "https://example.invalid/image.jpg"):
            with self.subTest(asset=asset), self.assertRaises(ValueError):
                self.save(thumbnail_mode="custom", thumbnail_asset=asset)
        with self.assertRaises(Blocked):
            self.save(thumbnail_mode="custom", thumbnail_asset=missing)
        asset = self.cover()
        with self.assertRaises(ValueError):
            self.save(thumbnail_mode="generated", thumbnail_asset=asset["asset_id"])
        self.assertEqual(publishing.status(self.cfg, self.db)["revision"], 0)

    def test_per_job_title_and_cover_override_profile_with_explicit_generated_choice(self):
        asset = self.cover()
        self.save(title_template="Profil başlığı", thumbnail_mode="custom", thumbnail_asset=asset["asset_id"])
        inherited = self.resolve()
        self.assertEqual(inherited["thumbnail_asset"], asset["asset_id"])
        job = dict(self.job, review={"title": "Seçtiğim   başlık", "thumbnail_asset": None})
        selected = self.resolve(job)
        self.assertEqual((selected["title"], selected["thumbnail_mode"], selected["thumbnail_asset"]),
                         ("Seçtiğim başlık", "generated", None))
        replacement = self.cover(kind="JPEG", color=(100, 30, 10))
        overridden = self.resolve(dict(self.job, review={"thumbnail_asset": replacement["asset_id"]}))
        self.assertEqual(overridden["thumbnail_asset"], replacement["asset_id"])

    def test_resolved_plan_is_unchanged_after_profile_edit(self):
        first = self.cover()
        self.save(title_template="İlk başlık", thumbnail_mode="custom", thumbnail_asset=first["asset_id"])
        plan = self.resolve()
        second = self.cover(color=(5, 240, 45))
        self.save(title_template="Yeni başlık", thumbnail_asset=second["asset_id"])
        name = publishing.materialize_cover(self.cfg, plan, self.root / "job")
        self.assertEqual(plan["title"], "İlk başlık")
        self.assertEqual((self.root / "job" / name).read_bytes(), picture())
        self.assertEqual(self.resolve()["thumbnail_asset"], second["asset_id"])

    def test_jpeg_png_assets_keep_chosen_bytes_detected_type_and_safe_public_metadata(self):
        for kind, ext, mime in (("JPEG", "jpg", "image/jpeg"), ("PNG", "png", "image/png")):
            with self.subTest(kind=kind):
                raw = picture(kind)
                info = publishing.store_cover(self.cfg, raw)
                expected_id = hashlib.sha256(raw).hexdigest() + "." + ext
                self.assertEqual(info["asset_id"], expected_id)
                self.assertEqual((info["mime"], info["size"], info["width"], info["height"]), (mime, len(raw), 64, 36))
                self.assertEqual(info["url"], "/media/covers/" + expected_id)
                path = publishing.cover_path(self.cfg, expected_id)
                self.assertEqual(path.read_bytes(), raw)
                self.assertNotIn(str(self.root), json.dumps(info))
                original = path.stat().st_mtime_ns
                self.assertEqual(publishing.store_cover(self.cfg, raw), info)
                self.assertEqual(path.stat().st_mtime_ns, original)

    def test_duplicate_concurrent_store_is_atomic_and_idempotent(self):
        raw = picture()
        with ThreadPoolExecutor(max_workers=2) as pool:
            results = list(pool.map(lambda _: publishing.store_cover(self.cfg, raw), range(2)))
        self.assertEqual(results[0], results[1])
        covers = Path(self.cfg["data_dir"]) / "covers"
        self.assertEqual(sorted(p.name for p in covers.iterdir()), [results[0]["asset_id"]])

    def test_bad_oversized_and_unsupported_image_inputs_are_rejected_without_assets(self):
        invalid = [b"", b"not an image", picture()[:30], b"x" * (publishing.MAX_COVER_BYTES + 1),
                   picture("GIF"), "image text"]
        for raw in invalid:
            with self.subTest(kind=type(raw).__name__, length=len(raw)), self.assertRaises(ValueError):
                publishing.store_cover(self.cfg, raw)
        self.assertFalse((Path(self.cfg["data_dir"]) / "covers").exists())

    def test_dimension_pixel_and_animation_limits_are_checked_before_materialization(self):
        with self.assertRaises(ValueError):
            publishing.store_cover(self.cfg, picture(size=(8193, 1)))
        with patch.object(publishing, "MAX_COVER_PIXELS", 100):
            with self.assertRaises(ValueError):
                publishing.store_cover(self.cfg, picture())
        stream = io.BytesIO()
        Image.new("RGB", (16, 16), "red").save(stream, format="PNG", save_all=True,
                                               append_images=[Image.new("RGB", (16, 16), "blue")], duration=50)
        with self.assertRaises(ValueError):
            publishing.store_cover(self.cfg, stream.getvalue())

    def test_asset_path_rejects_arbitrary_paths_urls_and_extension_changes(self):
        valid = self.cover()
        for value in ("../" + valid["asset_id"], "/tmp/a.png", "a\\b.png", "https://example.invalid/a.jpg",
                      valid["asset_id"].upper(), "a" * 64 + ".jpeg", None, 1):
            with self.subTest(value=value), self.assertRaises(ValueError):
                publishing.cover_path(self.cfg, value)

    def test_corrupted_asset_is_preserved_and_never_overwritten(self):
        raw = picture()
        asset = publishing.store_cover(self.cfg, raw)
        path = publishing.cover_path(self.cfg, asset["asset_id"])
        corrupted = raw[:-1] + bytes([raw[-1] ^ 1])
        before = path.stat()
        path.write_bytes(corrupted)
        os.utime(path, ns=(before.st_atime_ns, before.st_mtime_ns))
        for operation in (lambda: publishing.cover_path(self.cfg, asset["asset_id"]),
                          lambda: publishing.store_cover(self.cfg, raw),
                          lambda: self.save(thumbnail_mode="custom", thumbnail_asset=asset["asset_id"])):
            with self.assertRaises(Blocked):
                operation()
        self.assertEqual(path.read_bytes(), corrupted)

    def test_symbolic_cover_files_and_directories_are_not_followed_or_overwritten(self):
        outside = self.root / "outside.png"
        raw = picture()
        outside.write_bytes(raw)
        covers = Path(self.cfg["data_dir"]) / "covers"
        covers.mkdir()
        asset_id = hashlib.sha256(raw).hexdigest() + ".png"
        linked = covers / asset_id
        try:
            linked.symlink_to(outside)
        except OSError:
            self.skipTest("Symbolic links unavailable on this OS/account")
        with self.assertRaises(Blocked):
            publishing.store_cover(self.cfg, raw)
        with self.assertRaises(Blocked):
            publishing.cover_path(self.cfg, asset_id)
        linked.unlink()
        covers.rmdir()
        outside_dir = self.root / "outside-dir"
        outside_dir.mkdir()
        covers.symlink_to(outside_dir, target_is_directory=True)
        with self.assertRaises(Blocked):
            publishing.store_cover(self.cfg, raw)
        self.assertEqual(outside.read_bytes(), raw)
        self.assertEqual(list(outside_dir.iterdir()), [])

    def test_materialized_cover_reuses_only_identical_bytes(self):
        asset = self.cover()
        self.save(thumbnail_mode="custom", thumbnail_asset=asset["asset_id"])
        plan = self.resolve()
        folder = self.root / "job"
        name = publishing.materialize_cover(self.cfg, plan, folder)
        record = publishing.cover_record(folder, name)
        self.assertEqual(publishing.verify_cover(folder, record), folder / name)
        self.assertEqual(publishing.materialize_cover(self.cfg, plan, folder), name)
        before = (folder / name).stat()
        (folder / name).write_bytes(picture(color=(100, 200, 50)))
        os.utime(folder / name, ns=(before.st_atime_ns, before.st_mtime_ns))
        with self.assertRaises(Blocked):
            publishing.verify_cover(folder, record)
        with self.assertRaises(Blocked):
            publishing.materialize_cover(self.cfg, plan, folder)

    def test_cover_record_validates_image_and_every_snapshot_field(self):
        folder = self.root / "job"
        folder.mkdir()
        (folder / "thumbnail.jpg").write_bytes(picture("JPEG"))
        original = publishing.cover_record(folder, "thumbnail.jpg")
        for patch_value in ({"sha256": "0" * 64}, {"size": original["size"] + 1}, {"size": True},
                            {"width": True}, {"width": 65}, {"mime": "image/png"}, {"file": "../thumbnail.jpg"},
                            {"unexpected": 1}):
            with self.subTest(fields=patch_value), self.assertRaises(Blocked):
                publishing.verify_cover(folder, dict(original, **patch_value))
        (folder / "wrong.jpg").write_bytes(picture("PNG"))
        with self.assertRaises(Blocked):
            publishing.cover_record(folder, "wrong.jpg")

    def test_generated_plan_does_not_write_custom_cover_or_read_unused_asset(self):
        folder = self.root / "job"
        plan = self.resolve()
        self.assertIsNone(publishing.materialize_cover(self.cfg, plan, folder))
        self.assertFalse(folder.exists())
        for fields in ({"version": True}, {"privacy": "public"}, {"thumbnail_mode": "custom", "thumbnail_asset": "../bad.jpg"}):
            with self.subTest(fields=fields), self.assertRaises(Blocked):
                publishing.materialize_cover(self.cfg, dict(plan, **fields), folder)
        asset = self.cover()
        self.save(thumbnail_mode="custom", thumbnail_asset=asset["asset_id"])
        publishing.cover_path(self.cfg, asset["asset_id"]).unlink()
        override = self.resolve(dict(self.job, review={"thumbnail_asset": None}))
        self.assertEqual(override["thumbnail_mode"], "generated")

    def test_hardlink_cover_file_is_rejected(self):
        raw = picture()
        asset = publishing.store_cover(self.cfg, raw)
        cover = publishing.cover_path(self.cfg, asset["asset_id"])
        alias = self.root / "hardlink-cover.png"
        os.link(cover, alias)
        with self.assertRaises(Blocked):
            publishing.cover_path(self.cfg, asset["asset_id"])
        alias.unlink()
        job_dir = self.root / "job-hardlink"
        job_dir.mkdir()
        outside = self.root / "outside-cover.png"
        outside.write_bytes(raw)
        os.link(outside, job_dir / ("custom-cover-" + asset["asset_id"]))
        with self.assertRaises(Blocked):
            publishing.cover_record(job_dir, "custom-cover-" + asset["asset_id"])


if __name__ == "__main__":
    unittest.main()
