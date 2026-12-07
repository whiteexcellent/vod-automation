"""Retention safety regressions; every byte and SQLite row lives in a tempdir."""

import hashlib
import errno
import json
import os
import shutil
import stat
import tempfile
import threading
import time
import unittest
from concurrent.futures import ThreadPoolExecutor
from pathlib import Path
from types import SimpleNamespace
from unittest.mock import patch

from vod import runtime, storage
from vod.config import DEFAULTS
from vod.db import DB
from vod.locking import WorkerLock


class StorageTests(unittest.TestCase):
    def setUp(self):
        self.temp = tempfile.TemporaryDirectory(prefix="vod-storage-offline-")
        self.addCleanup(self.temp.cleanup)
        self.root = Path(self.temp.name)
        self.cfg = dict(DEFAULTS, data_dir=str(self.root / "data"), minimum_free_gb=0,
                        recordings_dir=str(self.root / "recordings"), dry_run=False,
                        youtube_token=str(self.root / "unused-token.json"),
                        youtube_client_secrets=str(self.root / "unused-client.json"))
        Path(self.cfg["recordings_dir"]).mkdir()
        self.db = DB(self.cfg["data_dir"])
        self.policy = dict(storage.DEFAULT_POLICY, min_age_days=1, keep_latest=0)
        self.index = 0

    @staticmethod
    def sha(content):
        return hashlib.sha256(content).hexdigest()

    def job(self, *, state="completed", shorts=0, approved=True, uploaded=True, age_days=45,
            kind="file", source=None):
        self.index += 1
        original = self.root / "recordings" / f"OBS-{self.index}.mkv"
        original.write_bytes(b"original recording never deleted " + str(self.index).encode())
        source = source or (str(original) if kind == "file" else "https://example.invalid/vod/" + str(self.index))
        jid = self.db.enqueue(source, kind, "Storage fixture " + str(self.index))
        folder = Path(self.cfg["data_dir"]) / "jobs" / jid
        folder.mkdir(parents=True)
        content = b"uploaded VOD fixture " + str(self.index).encode()
        (folder / "vod-01.mp4").write_bytes(content)
        part = {"file": "vod-01.mp4", "size": len(content), "sha256": self.sha(content)}
        (folder / "prepared.json").write_text(json.dumps({"parts": [part], "source": {"path": str(original)}}))
        cover = b"preserved cover"
        (folder / "thumbnail.jpg").write_bytes(cover)
        (folder / "quality.json").write_text('{"preserved":true}')
        (folder / "transcript.json").write_text('{"preserved":true}')
        (folder / "source.media").write_bytes(b"preserved downloaded original")
        (folder / "kick-source.mp4").write_bytes(b"preserved kick original")
        cover_sha = self.sha(cover)
        result = {"media": [part["file"]], "shorts": [], "thumbnail": "thumbnail.jpg",
                  "publication": {"version": 1, "privacy": "private", "cover": {"sha256": cover_sha}},
                  "videos": [{"id": f"video{self.index:06d}", "file": part["file"], "status": "processed",
                              "privacy": "private", "expected_privacy": "private",
                              "thumbnail": {"required": True, "state": "applied", "sha256": cover_sha}}]}
        self.db.save_upload(jid + ":" + part["file"], "https://example.invalid/session", result["videos"][0]["id"],
                            len(content), self.sha(content), "uploaded")
        for index in range(1, shorts + 1):
            name = f"short-{index:02}.mp4"
            short_bytes = b"Short fixture " + str(index).encode()
            (folder / name).write_bytes(short_bytes)
            (folder / (name[:-4] + ".ass")).write_text("preserved subtitle")
            (folder / (name[:-4] + ".json")).write_text(json.dumps({"file": name, "size": len(short_bytes),
                "sha256": self.sha(short_bytes), "signature": {"version": 3}}))
            result["shorts"].append(name)
            if uploaded:
                remote = f"short{self.index:04d}{index:02d}"
                result["videos"].append({"id": remote, "file": name, "status": "processed",
                                         "privacy": "private", "expected_privacy": "private"})
                self.db.save_upload(jid + ":" + name, "https://example.invalid/session", remote,
                                    len(short_bytes), self.sha(short_bytes), "uploaded")
        self.db.finish(jid, state, result=result)
        if approved and shorts:
            self.db.review(jid, approved_shorts=result["shorts"])
        with self.db.conn() as connection:
            connection.execute("UPDATE jobs SET updated=? WHERE id=?", (time.time() - age_days * 86400, jid))
        return jid, folder, original, result

    def proposed(self, **kwargs):
        return storage.plan(self.cfg, self.db, policy=self.policy, **kwargs)

    def enable(self):
        return storage.save_settings(self.db, dict(self.policy, enabled=True, expected_revision=storage.settings(self.db)["revision"]))

    def symlink(self, path, target, *, directory=False):
        try:
            path.symlink_to(target, target_is_directory=directory)
        except OSError as exc:
            if ((os.name == "nt" and getattr(exc, "winerror", None) in (50, 1314))
                    or exc.errno in (errno.ENOSYS, errno.ENOTSUP)):
                self.skipTest("This account or filesystem cannot create symbolic links")
            raise

    def canonical_spelling(self):
        # Emulate Windows expanding an 8.3 ancestor while actual I/O continues
        # through the original spelling. Keep this regression runnable on Linux.
        realpath = os.path.realpath
        root = Path(realpath(self.root))
        expanded = root.parent / ("canonical-" + root.name)
        def resolve(value, *args, **kwargs):
            current = Path(realpath(value, *args, **kwargs))
            try:
                return str(expanded / current.relative_to(root))
            except ValueError:
                return str(current)
        return patch.object(storage.os.path, "realpath", side_effect=resolve)

    def test_default_policy_off_cas_and_source_delete_rejected(self):
        initial = storage.settings(self.db)
        self.assertFalse(initial["enabled"])
        self.assertEqual(initial["revision"], 0)
        self.assertIsNone(initial["config_error"])
        with self.assertRaises(storage.StorageError):
            storage.save_settings(self.db, {"enabled": True})
        saved = self.enable()
        self.assertTrue(saved["enabled"])
        self.assertEqual(saved["revision"], 1)
        with self.assertRaises(storage.StorageError):
            storage.save_settings(self.db, {"enabled": True, "expected_revision": 0})
        for invalid in ({"delete_sources": True}, {"enabled": "true"}, {"min_age_days": 0},
                        {"keep_latest": True}, {"max_delete_bytes": -1}, {"max_delete_bytes": float("inf")},
                        {"min_age_days": 3651}):
            with self.subTest(invalid=invalid), self.assertRaises(storage.StorageError):
                storage.save_settings(self.db, dict(invalid, expected_revision=1))

    def test_corrupt_settings_fail_closed_and_need_disabled_repair(self):
        self.db.setting(storage.POLICY_KEY, {"enabled": "yes"})
        status = storage.settings(self.db)
        self.assertFalse(status["enabled"])
        self.assertTrue(status["config_error"])
        self.assertEqual(storage.auto_cleanup(self.cfg, self.db)["reason"], "invalid_retention_settings")
        with self.assertRaises(storage.StorageError):
            self.enable()
        fixed = storage.save_settings(self.db, {"enabled": False, "expected_revision": 0})
        self.assertIsNone(fixed["config_error"])
        self.assertFalse(fixed["enabled"])

    def test_windows_path_and_handle_times_share_creation_identity_without_relaxing_other_fields(self):
        # Native Python 3.12 reports birth time through path ctime and change
        # time through fstat ctime. The same file must compare consistently.
        common = {"st_dev": 9, "st_ino": 12345, "st_size": 100,
                  "st_mtime_ns": 1796516897036341400, "st_mode": stat.S_IFREG | 0o600,
                  "st_nlink": 1, "st_birthtime_ns": 1796516897035341400}
        named = SimpleNamespace(**common, st_ctime_ns=common["st_birthtime_ns"])
        opened = SimpleNamespace(**common, st_ctime_ns=common["st_birthtime_ns"] + 1000000)
        with patch.object(storage.os, "name", "nt"):
            expected = storage._fingerprint(named)
            self.assertTrue(storage._same_file(opened, expected))
            for key, changed in (("st_dev", 10), ("st_ino", 12346), ("st_size", 101),
                                 ("st_mtime_ns", common["st_mtime_ns"] + 100),
                                 ("st_birthtime_ns", common["st_birthtime_ns"] + 100),
                                 ("st_nlink", 2), ("st_mode", stat.S_IFLNK | 0o600)):
                with self.subTest(field=key):
                    altered = SimpleNamespace(**dict(vars(opened), **{key: changed}))
                    self.assertFalse(storage._same_file(altered, expected))
        with patch.object(storage.os, "name", "posix"):
            self.assertFalse(storage._same_file(opened, storage._fingerprint(named)))

    @unittest.skipUnless(os.name == "nt", "Windows directory sharing must be checked natively")
    def test_windows_directory_data_access_pins_leaf_and_ancestors(self):
        parent = self.root / "pin-parent"
        folder = parent / "pin-child"
        folder.mkdir(parents=True)
        with storage._Dir(folder) as directory:
            for path in (folder, parent, self.root):
                with self.subTest(component=path.name), self.assertRaises(OSError):
                    path.rename(path.with_name(path.name + "-renamed"))
                directory.assert_current()

    @unittest.skipUnless(os.name == "nt", "Windows lstat/fstat interoperability regression")
    def test_windows_real_path_and_read_handle_fingerprints_match_after_metadata_change(self):
        path = self.root / "fingerprint-fixture.bin"
        path.write_bytes(b"unchanged fixture")
        original = path.stat()
        os.utime(path, ns=(original.st_atime_ns, original.st_mtime_ns - 1000000000))
        expected = storage._fingerprint(path.lstat())
        with storage._Dir(self.root) as directory:
            for deleting in (False, True):
                fd = directory.open_file(path.name, delete=deleting)
                try:
                    self.assertTrue(storage._same_file(os.fstat(fd), expected))
                    self.assertEqual(os.read(fd, 100), b"unchanged fixture")
                finally:
                    os.close(fd)

    def test_inventory_reports_disk_breakdown_and_waiting_headroom_without_writing(self):
        jid, folder, original, _ = self.job()
        waiting, _, _, _ = self.job(state="waiting_space")
        with self.db.conn() as connection:
            connection.execute("UPDATE jobs SET wait_info=? WHERE id=?",
                               (json.dumps({"required_bytes": 15000}), waiting))
            before = list(connection.execute("SELECT * FROM jobs"))
        disk = shutil._ntuple_diskusage(100000, 90000, 10000)
        with patch.object(storage.shutil, "disk_usage", return_value=disk):
            report = storage.inventory(self.cfg, self.db)
            proposed = self.proposed()
        self.assertFalse(report["truncated"])
        self.assertEqual(report["disk"]["free_bytes"], 10000)
        self.assertEqual(report["waiting_space"]["jobs"][0]["shortage_bytes"], 5000)
        self.assertGreater(report["categories"]["downloaded_sources"]["bytes"], 0)
        self.assertEqual(report["totals"]["reclaimable_bytes"], (folder / "vod-01.mp4").stat().st_size)
        self.assertEqual(proposed["free_after_bytes_estimate"], 10000 + proposed["estimated_reclaimable_bytes"])
        self.assertEqual([item["job_id"] for item in proposed["candidates"]], [jid])
        self.assertTrue(original.exists())
        self.assertTrue((folder / "vod-01.mp4").exists())
        with self.db.conn() as connection:
            after = list(connection.execute("SELECT * FROM jobs"))
        self.assertEqual([tuple(row) for row in before], [tuple(row) for row in after])

    def test_plan_age_keep_latest_bytes_and_job_selection(self):
        old, folder, _, _ = self.job(age_days=90)
        middle, _, _, _ = self.job(age_days=60)
        newest, _, _, _ = self.job(age_days=1)
        policy = dict(self.policy, keep_latest=1, min_age_days=30,
                      max_delete_bytes=(folder / "vod-01.mp4").stat().st_size)
        proposed = storage.plan(self.cfg, self.db, policy=policy)
        self.assertEqual([item["job_id"] for item in proposed["candidates"]], [old])
        self.assertEqual({item["job_id"]: item["reason"] for item in proposed["skipped"]},
                         {middle: "deletion_byte_limit", newest: "keep_latest"})
        selected = storage.plan(self.cfg, self.db, policy=self.policy, job_ids=[middle])
        self.assertEqual([item["job_id"] for item in selected["candidates"]], [middle])

    def test_all_noncompleted_states_are_protected(self):
        states = ("queued", "retry", "blocked", "failed", "prepared", "running", "uploaded", "processing", "waiting_space")
        for state in states:
            self.job(state=state)
        proposed = self.proposed()
        self.assertIsNone(proposed["token"])
        self.assertEqual(proposed["candidates"], [])
        self.assertEqual(len(proposed["skipped"]), len(states))

    def test_incomplete_private_verification_and_upload_history_protect_job(self):
        variants = ("public", "missing_privacy", "processing", "missing_cover", "missing_upload", "wrong_sha", "extra_upload")
        for variant in variants:
            jid, _, _, result = self.job()
            if variant == "public":
                result["videos"][0]["privacy"] = "public"
            elif variant == "missing_privacy":
                result["videos"][0].pop("privacy")
            elif variant == "processing":
                result["videos"][0]["status"] = "processing"
            elif variant == "missing_cover":
                result["videos"][0]["thumbnail"]["state"] = "pending"
            elif variant in ("missing_upload", "wrong_sha"):
                with self.db.conn() as connection:
                    if variant == "missing_upload":
                        connection.execute("DELETE FROM uploads WHERE id=?", (jid + ":vod-01.mp4",))
                    else:
                        connection.execute("UPDATE uploads SET sha=? WHERE id=?", ("0" * 64, jid + ":vod-01.mp4"))
            else:
                self.db.save_upload(jid + ":unrecognized.mp4", None, None, 42, "0" * 64, "initializing")
            self.db.finish(jid, "completed", result=result)
        proposed = self.proposed()
        self.assertIsNone(proposed["token"])
        self.assertEqual(len(proposed["skipped"]), len(variants))

    def test_unreviewed_unuploaded_and_untracked_shorts_protect_entire_job(self):
        self.job(shorts=1, approved=False)
        self.job(shorts=1, approved=True, uploaded=False)
        _, folder, _, _ = self.job()
        (folder / "short-01.mp4").write_bytes(b"new unreviewed short")
        proposed = self.proposed()
        self.assertIsNone(proposed["token"])
        self.assertEqual({item["reason"] for item in proposed["skipped"]},
                         {"unreviewed_shorts", "unuploaded_media_or_shorts", "untracked_media_or_shorts"})

    def test_cleanup_only_uploaded_copies_preserves_metadata_originals_and_idempotency(self):
        jid, folder, original, result = self.job(shorts=1, kind="kick_vod")
        prior = {item.name: item.read_bytes() for item in folder.iterdir() if item.name not in result["media"] + result["shorts"]}
        with self.db.conn() as connection:
            uploads_before = [tuple(row) for row in connection.execute("SELECT * FROM uploads ORDER BY id")]
            sources_before = [tuple(row) for row in connection.execute("SELECT * FROM sources ORDER BY fingerprint")]
        proposed = self.proposed()
        self.assertIsNotNone(proposed["token"])
        receipt = storage.cleanup(self.cfg, self.db, proposed["token"])
        self.assertEqual(receipt["retired_jobs"], [jid])
        self.assertEqual(receipt["deleted_files"], 2)
        self.assertEqual(receipt["failed"], [])
        self.assertEqual(receipt["skipped"], [])
        self.assertTrue(original.exists())
        self.assertTrue(folder.is_dir())
        self.assertFalse((folder / "vod-01.mp4").exists())
        self.assertFalse((folder / "short-01.mp4").exists())
        self.assertEqual({item.name: item.read_bytes() for item in folder.iterdir()}, prior)
        with self.db.conn() as connection:
            self.assertEqual([tuple(row) for row in connection.execute("SELECT * FROM uploads ORDER BY id")], uploads_before)
            self.assertEqual([tuple(row) for row in connection.execute("SELECT * FROM sources ORDER BY fingerprint")], sources_before)
        self.assertEqual(self.db.get(jid)["state"], "completed")
        self.assertEqual(self.db.get(jid)["result"], result)
        self.assertEqual(storage.retirement(self.db, jid)["status"], "retired")
        self.assertEqual(storage.cleanup(self.cfg, self.db, proposed["token"]), receipt)
        with self.assertRaises(ValueError):
            self.db.retry(jid, upload=True)
        with self.assertRaises(ValueError):
            self.db.review(jid, approved_shorts=[])

    def test_planned_output_becomes_another_jobs_source(self):
        jid, folder, _, _ = self.job()
        proposed = self.proposed()
        self.db.enqueue_file(folder / "vod-01.mp4", "Dependent workflow")
        result = storage.cleanup(self.cfg, self.db, proposed["token"])
        self.assertEqual(result["deleted_files"], 0)
        self.assertIn("source", result["skipped"][0]["reason"])
        self.assertTrue((folder / "vod-01.mp4").exists())
        self.assertIsNone(storage.retirement(self.db, jid))

    def test_existing_output_source_alias_is_protected(self):
        jid, folder, _, _ = self.job()
        alias = self.root / "source-alias.mkv"
        self.symlink(alias, folder / "vod-01.mp4")
        self.db.enqueue(str(alias), "file", "Source alias")
        proposed = self.proposed(job_ids=[jid])
        self.assertIsNone(proposed["token"])
        self.assertEqual(proposed["skipped"][0]["reason"], "output_is_a_recording_source")

    def test_output_in_configured_recordings_directory_is_protected(self):
        jid, folder, _, _ = self.job()
        # This protection is tested independently of symlink privileges.
        cfg = dict(self.cfg, recordings_dir=str(folder))
        self.assertIsNone(storage.plan(cfg, self.db, policy=self.policy, job_ids=[jid])["token"])

    def test_canonical_alias_source_blocks_planning_and_execution(self):
        existing, first, _, _ = self.job()
        planned, second, _, _ = self.job()
        proposed = self.proposed(job_ids=[planned])
        self.assertIsNotNone(proposed["token"])
        for folder in (first, second):
            self.db.enqueue_file(folder / "vod-01.mp4", "Dependent workflow")
        with self.canonical_spelling():
            blocked = self.proposed(job_ids=[existing])
            receipt = storage.cleanup(self.cfg, self.db, proposed["token"])
        self.assertIsNone(blocked["token"])
        self.assertEqual(blocked["skipped"][0]["reason"], "output_is_a_recording_source")
        self.assertEqual(receipt["deleted_files"], 0)
        self.assertIn("source", receipt["skipped"][0]["reason"])
        for jid, folder in ((existing, first), (planned, second)):
            self.assertTrue((folder / "vod-01.mp4").exists())
            self.assertIsNone(storage.retirement(self.db, jid))

    def test_canonical_alias_recordings_and_credentials_are_protected(self):
        jid, folder, _, _ = self.job()
        for key, value in (("recordings_dir", folder), ("youtube_token", folder / "vod-01.mp4"),
                           ("youtube_client_secrets", folder / "vod-01.mp4")):
            with self.subTest(reference=key), self.canonical_spelling():
                proposed = storage.plan(dict(self.cfg, **{key: str(value)}), self.db,
                                        policy=self.policy, job_ids=[jid])
                self.assertIsNone(proposed["token"])
                self.assertEqual(proposed["skipped"][0]["reason"], "output_is_a_recording_source")
        self.assertTrue((folder / "vod-01.mp4").exists())

    @unittest.skipUnless(os.name == "nt", "Windows 8.3 path expansion")
    def test_native_windows_short_data_path_preserves_referenced_output(self):
        import ctypes
        from ctypes import wintypes
        jid, folder, _, _ = self.job()
        long_root = Path(self.cfg["data_dir"]).resolve()
        get_short = ctypes.WinDLL("kernel32", use_last_error=True).GetShortPathNameW
        get_short.argtypes = (wintypes.LPCWSTR, wintypes.LPWSTR, wintypes.DWORD)
        get_short.restype = wintypes.DWORD
        size = get_short(str(long_root), None, 0)
        if not size:
            raise ctypes.WinError(ctypes.get_last_error())
        buffer = ctypes.create_unicode_buffer(size)
        copied = get_short(str(long_root), buffer, size)
        self.assertGreater(copied, 0)
        self.assertLess(copied, size)
        short_root = Path(buffer.value)
        if os.path.normcase(str(short_root)) == os.path.normcase(str(long_root)):
            self.skipTest("This filesystem does not expose a distinct 8.3 alias")
        self.assertEqual(short_root.resolve(), long_root)
        self.db.enqueue_file((folder / "vod-01.mp4").resolve(), "Long source path")
        cfg = dict(self.cfg, data_dir=str(short_root))
        proposed = storage.plan(cfg, DB(short_root), policy=self.policy, job_ids=[jid])
        self.assertIsNone(proposed["token"])
        self.assertEqual(proposed["skipped"][0]["reason"], "output_is_a_recording_source")
        self.assertTrue((folder / "vod-01.mp4").exists())

    def test_requeued_job_and_review_changes_invalidate_plan(self):
        jid, folder, _, _ = self.job()
        proposed = self.proposed()
        self.db.retry(jid, upload=True)
        receipt = storage.cleanup(self.cfg, self.db, proposed["token"])
        self.assertEqual(receipt["deleted_files"], 0)
        self.assertEqual(receipt["skipped"][0]["reason"], "job_or_upload_changed_since_plan")
        self.assertTrue((folder / "vod-01.mp4").exists())
        self.assertEqual(self.db.get(jid)["state"], "queued")

    def test_content_modified_after_plan_cannot_be_deleted(self):
        jid, folder, _, _ = self.job()
        proposed = self.proposed()
        target = folder / "vod-01.mp4"
        previous = target.stat()
        target.write_bytes(b"x" * previous.st_size)
        os.utime(target, ns=(previous.st_atime_ns, previous.st_mtime_ns))
        receipt = storage.cleanup(self.cfg, self.db, proposed["token"])
        self.assertEqual(receipt["deleted_files"], 0)
        self.assertTrue(target.exists())
        self.assertIsNone(storage.retirement(self.db, jid))

    def test_hash_detects_corrupt_bytes_even_if_stats_in_plan_match(self):
        jid, folder, _, _ = self.job()
        target = folder / "vod-01.mp4"
        target.write_bytes(b"x" * target.stat().st_size)
        proposed = self.proposed()
        self.assertIsNotNone(proposed["token"])
        receipt = storage.cleanup(self.cfg, self.db, proposed["token"])
        self.assertEqual(receipt["deleted_files"], 0)
        self.assertIn("checksum", receipt["skipped"][0]["reason"])
        self.assertTrue(target.exists())

    def test_new_short_after_plan_invalidates_entire_job(self):
        jid, folder, _, _ = self.job()
        proposed = self.proposed()
        (folder / "short-01.mp4").write_bytes(b"new unreviewed short")
        receipt = storage.cleanup(self.cfg, self.db, proposed["token"])
        self.assertEqual(receipt["deleted_files"], 0)
        self.assertIn("new_media_or_shorts", receipt["skipped"][0]["reason"])
        self.assertTrue((folder / "vod-01.mp4").exists())
        self.assertIsNone(storage.retirement(self.db, jid))

    def test_output_symlink_never_deletes_external_bytes(self):
        jid, folder, _, _ = self.job()
        target = folder / "vod-01.mp4"
        external = self.root / "external.mp4"
        target.rename(external)
        self.symlink(target, external)
        self.assertIsNone(self.proposed(job_ids=[jid])["token"])
        self.assertTrue(external.exists())
        self.assertTrue(target.is_symlink())

    def test_output_hardlink_never_deletes_external_bytes(self):
        # Hardlink coverage must still run on Windows without symlink privilege.
        jid, folder, _, _ = self.job()
        target = folder / "vod-01.mp4"
        external = self.root / "external.mp4"
        target.rename(external)
        os.link(external, target)
        self.assertIsNone(self.proposed(job_ids=[jid])["token"])
        self.assertTrue(external.exists())
        self.assertTrue(target.exists())

    def test_swapped_job_directory_after_plan_is_not_followed(self):
        jid, folder, _, _ = self.job()
        proposed = self.proposed()
        moved = folder.with_name("moved-original")
        folder.rename(moved)
        self.symlink(folder, moved, directory=True)
        receipt = storage.cleanup(self.cfg, self.db, proposed["token"])
        self.assertEqual(receipt["deleted_files"], 0)
        self.assertTrue((moved / "vod-01.mp4").exists())
        self.assertIsNone(storage.retirement(self.db, jid))

    def test_linked_jobs_parent_does_not_get_traversed(self):
        _, folder, _, _ = self.job()
        jobs = folder.parent
        moved = self.root / "external-jobs"
        jobs.rename(moved)
        self.symlink(jobs, moved, directory=True)
        report = storage.inventory(self.cfg, self.db)
        self.assertGreater(report["totals"]["links_or_special"], 0)
        self.assertEqual(report["totals"]["reclaimable_bytes"], 0)
        self.assertIsNone(self.proposed()["token"])
        self.assertTrue((moved / folder.name / "vod-01.mp4").exists())

    def test_inventory_entry_budget_fails_closed(self):
        self.job()
        report = storage.inventory(self.cfg, self.db, max_entries=2)
        self.assertTrue(report["truncated"])
        self.assertEqual(report["totals"]["reclaimable_bytes"], 0)
        self.assertTrue(all(not item["eligible"] for item in report["jobs"]))

    def test_bound_metadata_rejects_oversized_manifest(self):
        jid, folder, _, _ = self.job()
        with (folder / "prepared.json").open("wb") as handle:
            handle.truncate(storage.MAX_JSON_BYTES + 1)
        self.assertIsNone(self.proposed(job_ids=[jid])["token"])

    def test_database_text_budget_fails_closed_before_loading_large_results(self):
        _, folder, _, _ = self.job()
        with patch.object(storage, "MAX_METADATA_BYTES", 64):
            report = storage.inventory(self.cfg, self.db)
            self.assertTrue(report["truncated"])
            self.assertEqual(report["totals"]["reclaimable_bytes"], 0)
            with self.assertRaises(storage.StorageError):
                self.proposed()
        self.assertTrue((folder / "vod-01.mp4").exists())

    def test_expired_wrong_and_forged_plan_tokens_do_not_delete(self):
        _, folder, _, _ = self.job()
        proposed = self.proposed()
        with patch.object(storage.time, "time", return_value=proposed["expires_at"] + 1):
            with self.assertRaises(storage.StorageError):
                storage.cleanup(self.cfg, self.db, proposed["token"])
        for token in ("../vod-01.mp4", "x" * 43, None, {"path": str(folder)}):
            with self.subTest(token=token), self.assertRaises(storage.StorageError):
                storage.cleanup(self.cfg, self.db, token)
        self.assertTrue((folder / "vod-01.mp4").exists())

    def test_worker_lock_is_required_and_held_object_can_be_reused(self):
        _, folder, _, _ = self.job()
        proposed = self.proposed()
        with WorkerLock(self.cfg["data_dir"]) as held:
            with self.assertRaises(RuntimeError):
                storage.cleanup(self.cfg, self.db, proposed["token"])
            with self.assertRaises(storage.StorageError):
                storage.cleanup(self.cfg, self.db, proposed["token"], worker_lock=True)
            result = storage.cleanup(self.cfg, self.db, proposed["token"], worker_lock=held)
        self.assertEqual(result["deleted_files"], 1)
        self.assertFalse((folder / "vod-01.mp4").exists())

    def test_retirement_intent_precedes_any_deletion(self):
        jid, folder, _, _ = self.job()
        proposed = self.proposed()
        remove = storage._remove_file
        def inspect_marker(directory, item, **kwargs):
            marker = storage.retirement(self.db, jid)
            self.assertEqual(marker["status"], "retiring")
            self.assertTrue(marker["review_required"])
            remove(directory, item, **kwargs)
        with patch.object(storage, "_remove_file", side_effect=inspect_marker):
            storage.cleanup(self.cfg, self.db, proposed["token"])
        self.assertFalse((folder / "vod-01.mp4").exists())

    def test_retry_racing_with_cleanup_waits_then_refuses_retired_job(self):
        jid, _, _, _ = self.job()
        proposed = self.proposed()
        entered, release = threading.Event(), threading.Event()
        remove = storage._remove_file
        def delayed_remove(directory, item, **kwargs):
            entered.set()
            if not release.wait(5):
                raise RuntimeError("test gate timed out")
            return remove(directory, item, **kwargs)
        with patch.object(storage, "_remove_file", side_effect=delayed_remove), ThreadPoolExecutor(max_workers=2) as pool:
            cleaning = pool.submit(storage.cleanup, self.cfg, self.db, proposed["token"])
            self.assertTrue(entered.wait(5))
            retrying = pool.submit(self.db.retry, jid, True)
            release.set()
            self.assertEqual(cleaning.result(timeout=10)["retired_jobs"], [jid])
            with self.assertRaises(ValueError):
                retrying.result(timeout=10)
        self.assertEqual(self.db.get(jid)["state"], "completed")

    def test_filesystem_failure_keeps_intent_and_blocks_future_retry(self):
        jid, folder, _, _ = self.job()
        proposed = self.proposed()
        with patch.object(storage, "_remove_file", side_effect=PermissionError("private path must not leak")):
            receipt = storage.cleanup(self.cfg, self.db, proposed["token"])
        self.assertEqual(receipt["deleted_files"], 0)
        self.assertEqual(receipt["failed"][0]["reason"], "filesystem_operation_failed")
        self.assertTrue((folder / "vod-01.mp4").exists())
        self.assertEqual(storage.retirement(self.db, jid)["status"], "incomplete")
        with self.assertRaises(ValueError):
            self.db.retry(jid, upload=True)
        self.assertIsNone(self.proposed()["token"])

    def test_crash_after_durable_intent_keeps_job_protected(self):
        jid, folder, _, _ = self.job()
        proposed = self.proposed()
        with patch.object(storage, "_remove_file", side_effect=KeyboardInterrupt), self.assertRaises(KeyboardInterrupt):
            storage.cleanup(self.cfg, self.db, proposed["token"])
        self.assertEqual(storage.retirement(self.db, jid)["status"], "retiring")
        self.assertTrue((folder / "vod-01.mp4").exists())
        with self.assertRaises(ValueError):
            self.db.retry(jid, upload=True)
        with self.assertRaises(storage.StorageError):
            storage.cleanup(self.cfg, self.db, proposed["token"])

    def test_partial_failure_keeps_exact_receipt_and_remote_history(self):
        jid, folder, _, _ = self.job(shorts=1)
        proposed = self.proposed()
        remove = storage._remove_file
        def fail_on_short(directory, item, **kwargs):
            if item["name"].startswith("short-"):
                raise PermissionError("busy fixture")
            return remove(directory, item, **kwargs)
        with patch.object(storage, "_remove_file", side_effect=fail_on_short):
            receipt = storage.cleanup(self.cfg, self.db, proposed["token"])
        marker = storage.retirement(self.db, jid)
        self.assertEqual(receipt["deleted_files"], 1)
        self.assertEqual(marker["status"], "incomplete")
        self.assertEqual(marker["deleted_files"], ["vod-01.mp4"])
        self.assertTrue((folder / "short-01.mp4").exists())
        self.assertIsNotNone(self.db.upload(jid + ":vod-01.mp4")["video_id"])
        self.assertIsNotNone(self.db.upload(jid + ":short-01.mp4")["video_id"])

    @unittest.skipIf(os.name == "nt", "POSIX directory rename; Windows pins prevent this mutation")
    def test_directory_swap_after_last_database_check_is_rejected(self):
        jid, folder, _, _ = self.job()
        proposed = self.proposed()
        moved = self.root / "moved-do-not-delete"
        remove = storage._remove_file
        def swapped(directory, item, **kwargs):
            folder.rename(moved)
            folder.symlink_to(moved, target_is_directory=True)
            return remove(directory, item, **kwargs)
        with patch.object(storage, "_remove_file", side_effect=swapped):
            receipt = storage.cleanup(self.cfg, self.db, proposed["token"])
        self.assertEqual(receipt["deleted_files"], 0)
        self.assertTrue((moved / "vod-01.mp4").exists())
        self.assertEqual(storage.retirement(self.db, jid)["status"], "incomplete")

    def test_retired_scope_cannot_be_queued_as_a_new_source_even_after_bytes_are_gone(self):
        jid, folder, _, _ = self.job()
        proposed = self.proposed()
        storage.cleanup(self.cfg, self.db, proposed["token"])
        with self.db.conn() as connection:
            connection.execute("BEGIN IMMEDIATE")
            for source in (folder / "vod-01.mp4", folder / ".storage-quarantine-fixture" / "vod-01.mp4"):
                with self.assertRaises(ValueError):
                    storage.assert_source_allowed(connection, self.db.root, str(source))
            storage.assert_source_allowed(connection, self.db.root, str(self.root / "recordings" / "original.mkv"))
            storage.assert_source_allowed(connection, self.db.root, str(folder / "source.media"))
            storage.assert_source_allowed(connection, self.db.root, str(folder / "kick-source.mp4"))
        with self.assertRaises(ValueError):
            self.db.enqueue(str(folder / "vod-01.mp4"), "file", "Stale source reference")
        source_job = self.db.enqueue_file(folder / "kick-source.mp4", "Preserved original reuse")
        self.assertNotEqual(source_job, jid)

    @unittest.skipUnless(os.name == "nt", "Windows verified-handle sharing regression")
    def test_windows_verified_handle_prevents_same_size_write_after_hash(self):
        _, folder, _, _ = self.job()
        target = folder / "vod-01.mp4"
        proposed = self.proposed()
        recheck = storage._recheck
        def attempt_write(*args, **kwargs):
            with self.assertRaises(OSError):
                with target.open("r+b") as handle:
                    handle.write(b"x" * target.stat().st_size)
            return recheck(*args, **kwargs)
        with patch.object(storage, "_recheck", side_effect=attempt_write):
            receipt = storage.cleanup(self.cfg, self.db, proposed["token"])
        self.assertEqual(receipt["deleted_files"], 1)

    @unittest.skipIf(os.name == "nt", "POSIX quarantine regression; Windows uses handle disposition")
    def test_symlink_swap_at_atomic_rename_is_quarantined_without_deleting_target(self):
        jid, folder, _, _ = self.job()
        proposed = self.proposed()
        external = self.root / "external-do-not-delete.mp4"
        external.write_bytes(b"external data")
        target = folder / "vod-01.mp4"
        rename = storage.os.rename
        def swap_before_rename(source, destination, **kwargs):
            target.unlink()
            target.symlink_to(external)
            return rename(source, destination, **kwargs)
        with patch.object(storage.os, "rename", side_effect=swap_before_rename):
            receipt = storage.cleanup(self.cfg, self.db, proposed["token"])
        self.assertEqual(receipt["deleted_files"], 0)
        self.assertEqual(external.read_bytes(), b"external data")
        self.assertEqual(storage.retirement(self.db, jid)["status"], "incomplete")
        quarantines = list(folder.glob(".storage-quarantine-*"))
        self.assertEqual(len(quarantines), 1)
        self.assertTrue((quarantines[0] / target.name).is_symlink())

    def test_automatic_cleanup_respects_off_pause_and_dry_run(self):
        _, folder, _, _ = self.job()
        self.assertEqual(storage.auto_cleanup(self.cfg, self.db)["reason"], "retention_disabled")
        self.enable()
        self.assertEqual(storage.auto_cleanup(dict(self.cfg, dry_run=True), self.db)["reason"], "dry_run")
        runtime.save(self.cfg, self.db, {"paused": True})
        self.assertEqual(storage.auto_cleanup(self.cfg, self.db)["reason"], "automation_paused")
        self.assertTrue((folder / "vod-01.mp4").exists())

    def test_pause_during_hashing_wins_before_retirement_intent(self):
        jid, folder, _, _ = self.job()
        self.enable()
        verify = storage._verify_files
        def paused_during_verify(root, candidate):
            verified = verify(root, candidate)
            runtime.save(self.cfg, self.db, {"paused": True})
            return verified
        with patch.object(storage, "_verify_files", side_effect=paused_during_verify):
            receipt = storage.auto_cleanup(self.cfg, self.db)
        self.assertEqual(receipt["deleted_files"], 0)
        self.assertIn("paused", receipt["skipped"][0]["reason"])
        self.assertTrue((folder / "vod-01.mp4").exists())
        self.assertIsNone(storage.retirement(self.db, jid))

    def test_retention_disabled_or_revised_during_hashing_wins(self):
        jid, folder, _, _ = self.job()
        status = self.enable()
        verify = storage._verify_files
        def disabled_during_verify(root, candidate):
            verified = verify(root, candidate)
            storage.save_settings(self.db, {"enabled": False, "expected_revision": status["revision"]})
            return verified
        with patch.object(storage, "_verify_files", side_effect=disabled_during_verify):
            receipt = storage.auto_cleanup(self.cfg, self.db)
        self.assertEqual(receipt["deleted_files"], 0)
        self.assertTrue((folder / "vod-01.mp4").exists())
        self.assertIsNone(storage.retirement(self.db, jid))

    def test_manual_plan_rejects_stale_or_corrupt_retention_before_intent(self):
        jid, folder, _, _ = self.job()
        proposed = self.proposed()
        storage.save_settings(self.db, {"min_age_days": 365, "expected_revision": 0})
        with self.assertRaises(storage.StorageError):
            storage.cleanup(self.cfg, self.db, proposed["token"])
        self.assertIsNone(storage.retirement(self.db, jid))
        self.assertTrue((folder / "vod-01.mp4").exists())
        fresh = self.proposed()
        self.db.setting(storage.POLICY_KEY, {"revision": 1, "policy": {"enabled": "corrupt"}})
        with self.assertRaises(storage.StorageError):
            storage.cleanup(self.cfg, self.db, fresh["token"])
        self.assertIsNone(storage.retirement(self.db, jid))
        self.assertTrue((folder / "vod-01.mp4").exists())

    def test_manual_policy_change_during_hashing_wins_before_intent(self):
        jid, folder, _, _ = self.job()
        proposed = self.proposed()
        verify = storage._verify_files
        def settings_changed(root, candidate):
            verified = verify(root, candidate)
            storage.save_settings(self.db, {"keep_latest": 10, "expected_revision": 0})
            return verified
        with patch.object(storage, "_verify_files", side_effect=settings_changed):
            receipt = storage.cleanup(self.cfg, self.db, proposed["token"])
        self.assertEqual(receipt["deleted_files"], 0)
        self.assertIsNone(storage.retirement(self.db, jid))
        self.assertTrue((folder / "vod-01.mp4").exists())

    def test_opted_in_automatic_cleanup_uses_same_finite_plan_and_markers(self):
        jid, folder, original, _ = self.job()
        self.enable()
        receipt = storage.auto_cleanup(self.cfg, self.db)
        self.assertEqual(receipt["retired_jobs"], [jid])
        self.assertFalse((folder / "vod-01.mp4").exists())
        self.assertTrue(original.exists())

    def test_custom_cover_in_job_directory_is_categorized_and_preserved(self):
        jid, folder, _, _ = self.job()
        cover_file = folder / ("custom-cover-" + "a" * 64 + ".png")
        cover_file.write_bytes(b"custom-cover-bytes")
        report = storage.inventory(self.cfg, self.db)
        self.assertGreaterEqual(report["categories"]["covers"]["bytes"], len(b"custom-cover-bytes"))
        proposed = self.proposed()
        receipt = storage.cleanup(self.cfg, self.db, proposed["token"])
        self.assertEqual(receipt["retired_jobs"], [jid])
        self.assertTrue(cover_file.is_file())


if __name__ == "__main__":
    unittest.main()
