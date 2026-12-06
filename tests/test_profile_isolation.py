"""Sample/production isolation regressions; every database is temporary.

No test starts a server, makes a platform request, launches a media process,
or opens the user's production configuration/database.
"""

import contextlib
import io
import json
import os
from pathlib import Path
import tempfile
import unittest
from unittest.mock import patch

from vod import runtime
from vod.config import DEFAULTS, validate
from vod.db import DB
from vod.errors import Blocked
from vod.maintenance import SampleService
from vod.profiles import create_sample_config, ensure_database_profile


class ProfileIsolationTests(unittest.TestCase):
    def setUp(self):
        self.temp = tempfile.TemporaryDirectory(prefix="vod-profiles-")
        self.addCleanup(self.temp.cleanup)
        self.root = Path(self.temp.name).resolve()
        self.production_root = self.root / "production"
        self.sample_root = self.root / "sample"
        self.production_cfg = dict(DEFAULTS, data_dir=str(self.production_root), automation_paused=True,
                                   channel_slug="jantoo", _config_path=str(self.root / "config.json"))
        self.production_db = DB(self.production_root)
        runtime.save(self.production_cfg, self.production_db, {"paused": True})
        self.sample_cfg = dict(DEFAULTS, execution_profile="sample", data_dir=str(self.sample_root),
                               production_data_dir=str(self.production_root), automation_paused=True,
                               channel_slug="jantoo", dry_run=True)
        validate(self.sample_cfg)

    def sample_db(self):
        db = DB(self.sample_root)
        ensure_database_profile(self.sample_cfg, db)
        return db

    def link(self, target, destination, directory=False):
        try:
            destination.symlink_to(target, target_is_directory=directory)
        except OSError:
            self.skipTest("This Windows user cannot create test symlinks")

    def hardlink(self, target, destination):
        try:
            os.link(target, destination)
        except OSError:
            self.skipTest("This filesystem cannot create test hard links")

    def role_raw(self, db, raw):
        with db.conn() as connection:
            connection.execute("INSERT OR REPLACE INTO settings VALUES(?,?)", ("execution.profile", raw))

    def test_generated_sample_config_is_separate_paused_and_does_not_write_production(self):
        before = runtime.status(self.production_cfg, self.production_db)
        result = create_sample_config(self.production_cfg)
        saved = json.loads(Path(result["config_path"]).read_text(encoding="utf-8"))
        validate(saved)
        self.assertEqual(saved["execution_profile"], "sample")
        self.assertTrue(saved["automation_paused"])
        self.assertTrue(saved["dry_run"])
        self.assertNotEqual(Path(saved["data_dir"]), self.production_root)
        self.assertEqual(Path(saved["production_data_dir"]), self.production_root)
        self.assertFalse(Path(saved["data_dir"]).exists())
        self.assertEqual(runtime.status(self.production_cfg, self.production_db), before)
        with self.assertRaises(ValueError):
            create_sample_config(self.production_cfg)

    def test_same_nested_and_parent_data_paths_are_invalid_sample_profiles(self):
        for path in (self.production_root, self.production_root / "nested", self.root):
            with self.subTest(path=path), self.assertRaises(ValueError):
                validate(dict(self.sample_cfg, data_dir=str(path)))

    def test_sample_resume_and_reopen_leave_production_pause_and_queue_unchanged(self):
        jid = self.production_db.enqueue("synthetic original", "file", "Production fixture")
        self.production_db.finish(jid, "waiting_space")
        before_pause = runtime.status(self.production_cfg, self.production_db)
        before_job = self.production_db.get(jid)
        db = self.sample_db()
        state = runtime.save(self.sample_cfg, db, {"paused": False})
        self.assertFalse(state["paused"])
        reopened = DB(self.sample_root)
        ensure_database_profile(self.sample_cfg, reopened)
        self.assertFalse(runtime.status(self.sample_cfg, reopened)["paused"])
        self.assertEqual(runtime.status(self.production_cfg, self.production_db), before_pause)
        self.assertEqual(self.production_db.get(jid), before_job)
        for table in ("jobs", "uploads", "sources", "transfers", "streams", "events"):
            with reopened.conn() as connection:
                self.assertEqual(connection.execute("SELECT count(*) FROM " + table).fetchone()[0], 0)

    def test_cli_sample_resume_is_bound_to_only_its_own_database(self):
        from vod import app
        config = self.root / "config.sample.json"
        config.write_text(json.dumps(self.sample_cfg), encoding="utf-8")
        before = runtime.status(self.production_cfg, self.production_db)
        output = io.StringIO()
        with patch("sys.argv", ["vod.app", "--config", str(config), "resume"]), contextlib.redirect_stdout(output):
            app.main()
        self.assertFalse(json.loads(output.getvalue())["paused"])
        self.assertEqual(runtime.status(self.production_cfg, self.production_db), before)

    def test_symlinked_sample_database_cannot_resume_production(self):
        self.sample_root.mkdir()
        self.link(self.production_db.path, self.sample_root / "queue.sqlite")
        before = runtime.status(self.production_cfg, self.production_db)
        with self.assertRaises(Blocked):
            DB(self.sample_root)
        self.assertEqual(runtime.status(self.production_cfg, self.production_db), before)

    def test_hardlinked_sample_database_is_rejected_without_changing_shared_bytes(self):
        self.sample_root.mkdir()
        before = self.production_db.path.read_bytes()
        alias = self.sample_root / "queue.sqlite"
        self.hardlink(self.production_db.path, alias)
        with self.assertRaises(Blocked):
            DB(self.sample_root)
        self.assertEqual(self.production_db.path.read_bytes(), before)
        alias.unlink()
        self.assertTrue(runtime.status(self.production_cfg, self.production_db)["paused"])

    def test_database_alias_added_after_initialization_is_rejected_on_resume(self):
        db = self.sample_db()
        before = runtime.status(self.production_cfg, self.production_db)
        db.path.unlink()
        self.link(self.production_db.path, db.path)
        with self.assertRaises(Blocked):
            runtime.save(self.sample_cfg, db, {"paused": False})
        self.assertEqual(runtime.status(self.production_cfg, self.production_db), before)

    def test_linked_sqlite_sidecars_are_refused_before_constructor_or_connection(self):
        outside = self.root / "outside.bin"
        outside.write_bytes(b"protected outside fixture")
        self.sample_root.mkdir()
        for suffix in ("-wal", "-shm", "-journal"):
            with self.subTest(phase="constructor", suffix=suffix):
                alias = self.sample_root / ("queue.sqlite" + suffix)
                self.link(outside, alias)
                with self.assertRaises(Blocked):
                    DB(self.sample_root)
                alias.unlink()
                self.assertFalse((self.sample_root / "queue.sqlite").exists())
        db = self.sample_db()
        for suffix in ("-wal", "-shm", "-journal"):
            with self.subTest(phase="connection", suffix=suffix):
                alias = self.sample_root / ("queue.sqlite" + suffix)
                self.link(outside, alias)
                with self.assertRaises(Blocked):
                    with db.conn():
                        self.fail("Unsafe sidecar must be rejected before SQLite opens it")
                alias.unlink()
        self.assertEqual(outside.read_bytes(), b"protected outside fixture")

    def test_hardlinked_sqlite_sidecars_are_refused_and_preserved(self):
        db = self.sample_db()
        outside = self.root / "outside.bin"
        outside.write_bytes(b"protected outside fixture")
        for suffix in ("-wal", "-shm", "-journal"):
            with self.subTest(suffix=suffix):
                alias = self.sample_root / ("queue.sqlite" + suffix)
                self.hardlink(outside, alias)
                with self.assertRaises(Blocked):
                    runtime.save(self.sample_cfg, db, {"paused": False})
                alias.unlink()
                self.assertEqual(outside.read_bytes(), b"protected outside fixture")

    def test_nonregular_database_and_sidecar_are_refused(self):
        self.sample_root.mkdir()
        for suffix in ("", "-wal", "-shm", "-journal"):
            with self.subTest(suffix=suffix):
                directory = self.sample_root / ("queue.sqlite" + suffix)
                directory.mkdir()
                with self.assertRaises(Blocked):
                    DB(self.sample_root)
                directory.rmdir()

    def test_sample_root_directory_alias_is_refused(self):
        self.link(self.production_root, self.sample_root, directory=True)
        before = runtime.status(self.production_cfg, self.production_db)
        with self.assertRaises(Blocked):
            DB(self.sample_root)
        self.assertEqual(runtime.status(self.production_cfg, self.production_db), before)

    def test_plain_misdeclared_production_path_cannot_be_rebound_as_sample(self):
        jid = self.production_db.enqueue("synthetic original", "file", "Production fixture")
        before = self.production_db.get(jid)
        misleading = dict(self.sample_cfg, data_dir=str(self.production_root),
                          production_data_dir=str(self.root / "wrong-declared-production"))
        validate(misleading)  # Config paths alone cannot discover the true role.
        with self.assertRaises(Blocked):
            ensure_database_profile(misleading, self.production_db)
        self.assertEqual(self.production_db.get(jid), before)
        self.assertTrue(runtime.status(self.production_cfg, self.production_db)["paused"])

    def test_existing_runtime_settings_alone_prevent_unmarked_sample_adoption(self):
        misleading = dict(self.sample_cfg, data_dir=str(self.production_root),
                          production_data_dir=str(self.root / "wrong-declared-production"))
        before = runtime.status(self.production_cfg, self.production_db)
        with self.assertRaises(Blocked):
            ensure_database_profile(misleading, self.production_db)
        self.assertEqual(runtime.status(self.production_cfg, self.production_db), before)

    def test_production_profile_cannot_open_sample_role_and_paths_cannot_change(self):
        db = self.sample_db()
        with self.assertRaises(Blocked):
            ensure_database_profile(dict(DEFAULTS, data_dir=str(self.sample_root)), db)
        changed = dict(self.sample_cfg, production_data_dir=str(self.root / "different-production"))
        with self.assertRaises(Blocked):
            ensure_database_profile(changed, db)

    def test_corrupt_or_null_role_fails_closed_for_both_profiles(self):
        db = self.sample_db()
        production_cfg = dict(DEFAULTS, data_dir=str(self.sample_root))
        for raw in ("null", "false", "{}", "[]", "not JSON"):
            self.role_raw(db, raw)
            for cfg in (self.sample_cfg, production_cfg):
                with self.subTest(raw=raw, profile=cfg["execution_profile"]), self.assertRaises(Blocked):
                    ensure_database_profile(cfg, db)

    def test_role_cannot_bind_a_mismatched_database_object(self):
        unrelated = DB(self.root / "unrelated-empty")
        with self.assertRaises(Blocked):
            ensure_database_profile(self.sample_cfg, unrelated)
        with unrelated.conn() as connection:
            self.assertEqual(connection.execute("SELECT count(*) FROM settings").fetchone()[0], 0)

    def test_sample_service_refuses_production_records_before_starting_thread(self):
        db = self.sample_db()
        runtime.save(self.sample_cfg, db, {"paused": False})
        db.enqueue("synthetic injected original", "file", "Unexpected production fixture")
        service = SampleService(self.sample_cfg, db)
        with patch("vod.maintenance.threading.Thread", side_effect=AssertionError("No thread may start")), \
                self.assertRaises(Blocked):
            service.start("0" * 32)

    def test_lost_role_marker_with_saved_runtime_cannot_resume_through_cli(self):
        from vod import app
        db = self.sample_db()
        runtime.save(self.sample_cfg, db, {"paused": True})
        with db.conn() as connection:
            connection.execute("DELETE FROM settings WHERE key=?", ("execution.profile",))
        config = self.root / "config.sample.json"
        config.write_text(json.dumps(self.sample_cfg), encoding="utf-8")
        before = runtime.status(self.sample_cfg, db)
        with patch("sys.argv", ["vod.app", "--config", str(config), "resume"]), \
                contextlib.redirect_stderr(io.StringIO()), self.assertRaises(SystemExit) as caught:
            app.main()
        self.assertEqual(caught.exception.code, 2)
        self.assertEqual(runtime.status(self.sample_cfg, db), before)
        self.assertTrue(runtime.status(self.production_cfg, self.production_db)["paused"])


if __name__ == "__main__":
    unittest.main()
